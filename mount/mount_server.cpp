#include "ssh_client.hpp"
#include "mount_link.hpp"
#include "snappy_frame.hpp"
#include "export_watch.hpp"
#include "windows_root.hpp"
#include "byte_order.hpp"
#include <cstdlib>
#include "export_reads.hpp"
#include <atomic>
#include "mount_protocol.hpp"
#include <mutex>
#include <libssh/sftp.h>
#include <algorithm>
#include <array>
#include <stdexcept>
#include <bit>
#include <chrono>
#include <filesystem>
#include <cstring>
#include <iostream>
#include <memory>
#include <unordered_map>
#ifdef _WIN32
#include <fcntl.h>
#include <io.h>
#include <windows.h>
#else
#include <dirent.h>
#include <fcntl.h>
#include <unistd.h>
#include <sys/stat.h>
#include <sys/statvfs.h>
#endif

namespace {
using namespace ssho;
namespace fs = ssho::export_fs;
namespace io = LLFIO_V2_NAMESPACE;
using file = io::file_handle;
constexpr u32 max_handles = 1024;
constexpr u32 max_packet = 1024 * 1024;
static_assert(std::endian::native == std::endian::little);

struct failure { u32 code; };

struct input {
    str_view data;
    str_view take(size_t n) {
        if (n > data.size())
            throw failure{SSH_FX_BAD_MESSAGE};
        auto part = data.substr(0, n);
        data.remove_prefix(n);
        return part;
    }
    template<class T = u32> T number() {
        T n;
        std::memcpy(&n, take(sizeof n).data(), sizeof n);
        return std::byteswap(n);
    }
    str_view string() { return take(number()); }
    void finish() const {
        if (!data.empty())
            throw failure{SSH_FX_BAD_MESSAGE};
    }
};

#ifdef _WIN32
u32 windows_mode(DWORD attributes) {
    if (attributes & FILE_ATTRIBUTE_DIRECTORY)
        return 0040777;
    return attributes & FILE_ATTRIBUTE_READONLY ? 0100444 : 0100666;
}
#endif

struct attribute_change {
    u32 flags, options, mode{}, atime{}, mtime{};
    u64 size{};

    explicit attribute_change(input in, u32 opts = 0) : flags(in.number()), options(opts) {
        const auto omit = options & (update::omit_access | update::omit_write);
        const auto protection = options & (update::protect | update::unprotect);
        if ((options & ~update::mask) || omit == (update::omit_access | update::omit_write) ||
            (omit && !(flags & SSH_FILEXFER_ATTR_ACMODTIME)) ||
            ((options & update::shrink_only) &&
             (flags != SSH_FILEXFER_ATTR_SIZE || protection)) ||
            protection == (update::protect | update::unprotect) ||
            (protection && (flags & SSH_FILEXFER_ATTR_PERMISSIONS)))
            throw failure{SSH_FX_BAD_MESSAGE};
        // Decode the entire packet before the first mutation.
        if (flags & ~(SSH_FILEXFER_ATTR_SIZE | SSH_FILEXFER_ATTR_PERMISSIONS | SSH_FILEXFER_ATTR_ACMODTIME))
            throw failure{SSH_FX_OP_UNSUPPORTED};
        if (flags & SSH_FILEXFER_ATTR_SIZE) {
            size = in.number<u64>();
            if (size > INT64_MAX)
                throw failure{SSH_FX_FAILURE};
        }
        if (flags & SSH_FILEXFER_ATTR_PERMISSIONS)
            mode = in.number() & 07777;
        if (flags & SSH_FILEXFER_ATTR_ACMODTIME) {
            atime = in.number();
            mtime = in.number();
        }
        in.finish();
    }

#ifdef _WIN32
    void apply(HANDLE handle) const {
        FILE_BASIC_INFO info{};
        if ((flags & SSH_FILEXFER_ATTR_PERMISSIONS) || (options & (update::protect | update::unprotect))) {
            if (!GetFileInformationByHandleEx(handle, FileBasicInfo, &info, sizeof info))
                throw std::system_error(GetLastError(), std::system_category());
            DWORD attrs = info.FileAttributes;
            info = {};
            if (!(attrs & FILE_ATTRIBUTE_DIRECTORY)) {
                attrs &= ~(FILE_ATTRIBUTE_NORMAL | FILE_ATTRIBUTE_READONLY);
                if ((options & update::protect) || (!(options & update::unprotect) && !(mode & 0222)))
                    attrs |= FILE_ATTRIBUTE_READONLY;
                info.FileAttributes = attrs ? attrs : FILE_ATTRIBUTE_NORMAL;
            }
        }
        if (flags & SSH_FILEXFER_ATTR_SIZE) {
            FILE_END_OF_FILE_INFO end{};
            end.EndOfFile.QuadPart = size;
            if (!SetFileInformationByHandle(handle, FileEndOfFileInfo, &end, sizeof end))
                throw std::system_error(GetLastError(), std::system_category());
        }
        if (flags & SSH_FILEXFER_ATTR_ACMODTIME) {
            if (!(options & update::omit_access))
                info.LastAccessTime.QuadPart = (atime + 11644473600LL) * 10000000;
            if (!(options & update::omit_write))
                info.LastWriteTime.QuadPart = (mtime + 11644473600LL) * 10000000;
        }
        if ((info.FileAttributes || (flags & SSH_FILEXFER_ATTR_ACMODTIME)) &&
            !SetFileInformationByHandle(handle, FileBasicInfo, &info, sizeof info))
            throw std::system_error(GetLastError(), std::system_category());
    }
#else
    void apply(int fd) const {
        if (flags & SSH_FILEXFER_ATTR_SIZE) {
            if (ftruncate(fd, off_t(size)))
                throw std::system_error(errno, std::generic_category());
        }
        if (options & (update::protect | update::unprotect)) {
            struct stat current{};
            if (fstat(fd, &current))
                throw std::system_error(errno, std::generic_category());
            auto before = current.st_mode & 07777u;
            auto after = options & update::protect ? before & ~0222u : before | 0200u;
            if (!S_ISDIR(current.st_mode) && before != after && fchmod(fd, after))
                throw std::system_error(errno, std::generic_category());
        } else if (flags & SSH_FILEXFER_ATTR_PERMISSIONS) {
            if (fchmod(fd, mode))
                throw std::system_error(errno, std::generic_category());
        }
        if (flags & SSH_FILEXFER_ATTR_ACMODTIME) {
            const timespec times[] = {{atime, options & update::omit_access ? UTIME_OMIT : 0},
                                      {mtime, options & update::omit_write ? UTIME_OMIT : 0}};
            if (futimens(fd, times))
                throw std::system_error(errno, std::generic_category());
        }
    }
#endif
};

struct counters {
    u64 requests{}, received{}, sent{}, errors{};
};

struct reply {
    bool error{};
    str data;
    // Reserve the frame prefix so a reply takes one stream write under the lock.
    static constexpr usize prefix = sizeof(u32);
    static constexpr usize body = prefix + 1 + sizeof(u32);
    reply(u8 type, u32 id) : data(body, 0) {
        data[prefix] = char(type);
        set_id(id);
    }
    char type() const { return data[prefix]; }
    void set_id(u32 id) { store_uint(data.data() + prefix + 1, id); }
    void set_count(u32 count) { store_uint(data.data() + body, count); }
    void number(u32 n) {
        n = std::byteswap(n);
        data.append(reinterpret_cast<const char *>(&n), sizeof n);
    }
    void wide(u64 n) {
        number(u32(n >> 32));
        number(u32(n));
    }
    void string(str_view s) {
        number(u32(s.size()));
        data.append(s);
    }
    void attributes(u64 size, u32 mode, u32 atime, u32 mtime) {
        number(SSH_FILEXFER_ATTR_SIZE | SSH_FILEXFER_ATTR_PERMISSIONS | SSH_FILEXFER_ATTR_ACMODTIME);
        number(u32(size >> 32));
        number(u32(size));
        number(mode);
        number(atime);
        number(mtime);
    }
    u64 attributes(const io::handle &f) {
        using want = io::stat_t::want;
        io::stat_t st(f, want::type | want::size | want::perms | want::atim | want::mtim);
        bool dir = st.st_type == std::filesystem::file_type::directory;
        const bool link = st.st_type == std::filesystem::file_type::symlink;
        if (!dir && !link && st.st_type != std::filesystem::file_type::regular)
            throw failure{SSH_FX_OP_UNSUPPORTED};
#ifdef _WIN32
        FILE_BASIC_INFO info{};
        if (!GetFileInformationByHandleEx(f.native_handle().h, FileBasicInfo, &info, sizeof info))
            throw std::system_error(GetLastError(), std::system_category());
        u32 mode = windows_mode(info.FileAttributes);
#else
        u32 mode = (dir ? 0040000 : link ? 0120000 : 0100000) | (u32(st.st_perms) & 0777);
#endif
        using namespace std::chrono;
        attributes(st.st_size, mode, u32(duration_cast<seconds>(st.st_atim.time_since_epoch()).count()),
                   u32(duration_cast<seconds>(st.st_mtim.time_since_epoch()).count()));
        return st.st_size;
    }
    void send(export_link &link, counters *count = nullptr, u32 size = 0, bool snappy = false) {
        // Worker-local storage stays valid until the synchronous write returns.
        str *packet = &data;
        if (snappy && type() == SSH_FXP_DATA) {
            thread_local str encoded;
            constexpr auto payload = body + sizeof(u32);
            const auto length = load_uint<u32>(data.data() + body);
            const auto bytes = str_view(data).substr(payload, length);
            if (compress_payload(bytes, encoded, payload)) {
                std::memcpy(encoded.data(), data.data(), body);
                store_uint(encoded.data() + body, snappy_flag | u32(encoded.size() - payload));
                encoded.append(data, payload + length); // Optional EOF marker.
                packet = &encoded;
            }
        }
        store_uint(packet->data(), u32(packet->size() - prefix));
        link.write(*packet);
        static std::mutex metrics;
        if (count) {
            std::lock_guard lock(metrics);
            ++count->requests;
            count->received += size + 4;
            count->sent += packet->size();
            count->errors += error;
        }
    }
};

reply status(u32 id, u32 code = SSH_FX_OK) {
    reply out(SSH_FXP_STATUS, id);
    out.error = code != SSH_FX_OK && code != SSH_FX_EOF;
    out.number(code);
    out.string({});
    out.string({});
    return out;
}

fs::path relative_path(str_view name) {
    if (name.starts_with('/'))
        name.remove_prefix(1);
    if (name.empty())
        name = ".";
    if (name.find_first_of("\\:") != name.npos || name.contains('\0'))
        throw failure{SSH_FX_PERMISSION_DENIED};
    fs::path path(std::u8string_view(
        reinterpret_cast<const char8_t *>(name.data()), name.size()));
    if (path.has_root_path() || std::ranges::find(path, "..") != path.end())
        throw failure{SSH_FX_PERMISSION_DENIED};

    path = path.lexically_normal();
    if (path.filename().empty())
        path = path.parent_path();
    return path;
}

#ifdef _WIN32
bool management_name(wstr_view name) {
    auto equal = [&](const wchar_t *reserved) {
        return CompareStringOrdinal(name.data(), int(name.size()), reserved, -1, TRUE) == CSTR_EQUAL;
    };
    return equal(L"n") || equal(L".ssho");
}
#else
bool management_name(str_view name) { return name == "n" || name == ".ssho"; }
#endif

struct directory {
    bool filter_root;
    io::directory_handle handle;
#ifndef _WIN32
    struct closer { void operator()(DIR *d) const { closedir(d); } };
    box<DIR, closer> stream;
#endif

    directory(io::directory_handle h, bool filter) : filter_root(filter), handle(std::move(h)) {
#ifndef _WIN32
        int fd = fcntl(handle.native_handle().fd, F_DUPFD_CLOEXEC, 0);
        if (fd < 0)
            throw failure{SSH_FX_FAILURE};
        stream.reset(fdopendir(fd));
        if (!stream) {
            close(fd);
            throw failure{SSH_FX_FAILURE};
        }
#endif
    }

    // Keep the OS cursor, not a snapshot of the whole directory.
    opt<reply> ahead;
    bool exhausted{};

    reply read(u32 id, bool markers) {
        if (!markers)
            return page(id);
        if (exhausted && !ahead)
            return status(id, SSH_FX_EOF);
        auto current = ahead ? std::move(*ahead) : page(id);
        ahead.reset();
        if (current.type() != SSH_FXP_NAME)
            return current;
        current.set_id(id);
        if (!exhausted) {
            auto next = page(0);
            if (next.type() == SSH_FXP_NAME)
                ahead.emplace(std::move(next));
        }
        if (!ahead)
            current.data.push_back(1);
        return current;
    }

    reply page(u32 id) {
        reply out(SSH_FXP_NAME, id);
        out.data.reserve(34 * 1024);
        out.number(0);
        u32 count = 0;
#ifdef _WIN32
        // A single kernel batch including names, sizes and timestamps fits a 34K v3 reply.
        alignas(FILE_FULL_DIR_INFO) std::byte buffer[8192];
        while (!count) {
            if (!GetFileInformationByHandleEx(handle.native_handle().h, FileFullDirectoryInfo,
                                              buffer, sizeof buffer)) {
                if (GetLastError() == ERROR_NO_MORE_FILES) {
                    exhausted = true;
                    break;
                }
                throw failure{SSH_FX_FAILURE};
            }
            auto *p = buffer;
            for (;;) {
                const auto &item = *reinterpret_cast<const FILE_FULL_DIR_INFO *>(p);
                wstr_view name(item.FileName, item.FileNameLength / sizeof(wchar_t));
                if (name != L"." && name != L".." && !(filter_root && management_name(name)) &&
                    !(item.FileAttributes & FILE_ATTRIBUTE_REPARSE_POINT)) {
                    auto utf8 = fs::path(name).u8string();
                    out.string({reinterpret_cast<const char *>(utf8.data()), utf8.size()});
                    out.string({});
                    auto seconds = [](LARGE_INTEGER t) { return u32(t.QuadPart / 10000000 - 11644473600LL); };
                    out.attributes(item.EndOfFile.QuadPart,
                                   windows_mode(item.FileAttributes),
                                   seconds(item.LastAccessTime), seconds(item.LastWriteTime));
                    ++count;
                }
                if (!item.NextEntryOffset)
                    break;
                p += item.NextEntryOffset;
            }
        }
#else
        while (out.data.size() < reply::prefix + 32 * 1024) {
            errno = 0;
            auto *item = readdir(stream.get());
            if (!item) {
                if (errno)
                    throw failure{SSH_FX_FAILURE};
                exhausted = true;
                break;
            }
            str_view name(item->d_name);
            if (name == "." || name == ".." || (filter_root && management_name(name)))
                continue;
            struct stat st{};
            if (fstatat(dirfd(stream.get()), item->d_name, &st, AT_SYMLINK_NOFOLLOW)) {
                if (errno == ENOENT)
                    continue;
                throw failure{SSH_FX_FAILURE};
            }
            if (!S_ISREG(st.st_mode) && !S_ISDIR(st.st_mode) && !S_ISLNK(st.st_mode))
                continue;
            out.string(name);
            out.string({});
            out.attributes(st.st_size, st.st_mode, u32(st.st_atim.tv_sec), u32(st.st_mtim.tv_sec));
            ++count;
        }
#endif
        if (!count)
            return status(id, SSH_FX_EOF);
        out.set_count(count);
        return out;
    }
};

str wire_path(const fs::path &path) {
    auto bytes = path.u8string();
    str name(reinterpret_cast<const char *>(bytes.data()), bytes.size());
#ifdef _WIN32
    return windows_wire_root(std::move(name));
#else
    return name;
#endif
}

str host_name() {
    char name[256]{};
#ifdef _WIN32
    DWORD size = sizeof name;
    if (!GetComputerNameExA(ComputerNameDnsHostname, name, &size))
#else
    if (gethostname(name, sizeof name - 1))
#endif
        throw std::runtime_error("Cannot identify export host");
    return name;
}

fs::path login_home() {
#ifdef _WIN32
    auto home = _wgetenv(L"USERPROFILE");
#else
    auto home = std::getenv("HOME");
#endif
    if (!home || !fs::path(home).is_absolute())
        throw std::runtime_error("Missing login home");
    return std::filesystem::canonical(home);
}

fs::path requested_root(str_view name, const fs::path &home) {
    if (name == "~")
        return home;
    if (name.starts_with("~/")) {
        name.remove_prefix(2);
        while (name.starts_with('/'))
            name.remove_prefix(1);
        fs::path child(std::u8string_view(reinterpret_cast<const char8_t *>(name.data()), name.size()));
        if (child.has_root_path())
            throw std::invalid_argument("Invalid home-relative path");
        return home / child;
    }
#ifdef _WIN32
    auto normalized = windows_root(str(name));
    name = normalized;
#endif
    fs::path path(std::u8string_view(reinterpret_cast<const char8_t *>(name.data()), name.size()));
    if (path.is_absolute())
        return path;
    if (path.has_root_path())
        throw std::invalid_argument("Expected an absolute drive or share");
    return home / path;
}

struct session {
    io::path_handle root;
    bool read_only;
    fs::path cwd;
    bool stats;
    bool exclude_tree;
    export_link &link;
    bool markers{};
    bool snappy{};
    str decoded_write;
    box<fs::directory_watches> watches;

    str select(str_view request) {
        if (request.size() < 2 || request.size() > max_root + 1 || request.contains('\0') ||
            request.find_first_of("\r\n") != request.npos || (request.front() != 'r' && request.front() != 'w'))
            throw std::invalid_argument("Invalid mount root");
        read_only = request.front() == 'r';
        auto home = login_home();
        auto path = requested_root(request.substr(1), home);
#ifdef _WIN32
        constexpr auto platform = "windows";
        auto directory = io::directory_handle::directory({}, path).value();
        auto selected = wire_path(io::to_win32_path(directory, io::win32_path_namespace::dos).value());
        root = std::move(directory);
#else
        constexpr auto platform = "unix";
        root = io::path_handle::path(path).value();
        auto selected = wire_path(root.current_path().value());
#endif
        auto login = wire_path(home);
        for (const auto &dir : {str_view(selected), str_view(login)})
            if (!dir.starts_with('/') || dir.size() > max_root || dir.find_first_of("\r\n") != dir.npos)
                throw std::runtime_error("Invalid export directory");
        return str("\n") + platform + "\n" + login + "\n" + selected;
    }

    enum class source { local, direct, reverse };

    void negotiate(input in, reply &version, source mode) {
        opt<str_view> request;
        bool requested = false;
        while (!in.data.empty()) {
            auto name = in.string();
            auto value = in.string();
            if (name == mount_identity) {
                if (request)
                    throw std::invalid_argument("Duplicate mount request");
                request = value;
                continue;
            }
            if (value != "1")
                continue;
            markers |= name == end_markers;
            snappy |= name == "snappy@jay-waves.github.io";
            requested |= name == directory_watch;
        }
        if (request || mode != source::local) {
            if (!request || (mode != source::direct && *request != "peer"))
                throw std::invalid_argument("Missing or invalid mount request");
            auto paths = mode == source::direct ? select(*request) : str{};
            version.string(mount_identity);
            version.string(str(read_only ? "r" : "w") + (stats ? "1" : "0") + host_name() + paths);
            requested &= read_only;
        }
        if (snappy) {
            version.string("snappy@jay-waves.github.io");
            version.string("1");
        }
        if (markers) {
            version.string(end_markers);
            version.string("1");
        }
        if (!requested)
            return;
        try {
            watches = std::make_unique<fs::directory_watches>([this](str_view path) {
                reply event(directory_change, 0);
                event.string(path);
                event.send(link);
            });
        } catch (const std::system_error &) {
            return; // Advisory only. Normal TTL caching still works.
        }
        version.string(directory_watch);
        version.string("1");
    }

    fs::path resolve_path(str_view name, const directory *parent = nullptr) const {
        auto path = relative_path(name);
        if (!parent && !cwd.empty() && !name.starts_with('/'))
            path = path == "." ? cwd : cwd / path;
        if (parent ? parent->filter_root : exclude_tree) {
            const auto first = *path.begin();
            if (management_name(first.native()))
                throw failure{SSH_FX_PERMISSION_DENIED};
#ifdef _WIN32
            // Reject DOS aliases of hidden root entries.
            if (first.native().contains(L'~'))
                throw failure{SSH_FX_PERMISSION_DENIED};
#endif
        }
        return path;
    }

    struct entry {
        file f;
        u32 access;
        alignas(std::atomic_ref<u64>::required_alignment) u64 extent_hint{};
    };
    // Only the stream owner inserts or removes handles, between read groups.
    hash_map<str, entry> files;
    hash_map<str, directory> directories;
    u64 next = 0;

    void check_capacity() const {
        if (files.size() + directories.size() >= max_handles)
            throw failure{SSH_FX_FAILURE};
    }

    reply open(input in, u32 id, bool combined, const directory *parent = nullptr) {
        auto name = in.string();
        u32 flags = SSH_FXF_READ;
        bool writable_on_create = true;
        if (!combined) {
            flags = in.number();
            auto attrs = in.number();
            if (attrs == SSH_FILEXFER_ATTR_PERMISSIONS)
                writable_on_create = (in.number() & 0200) != 0;
            else if (attrs)
                throw failure{SSH_FX_OP_UNSUPPORTED};
        }
        in.finish();
        auto path = resolve_path(name, parent);
        using creation = file::creation;
        bool write = flags & SSH_FXF_WRITE;
        if ((write && read_only) || (!write && (flags & SSH_FXF_APPEND)))
            throw failure{SSH_FX_PERMISSION_DENIED};
        if (!(flags & (SSH_FXF_READ | SSH_FXF_WRITE)) ||
            flags & ~(SSH_FXF_READ | SSH_FXF_WRITE | SSH_FXF_APPEND | SSH_FXF_CREAT | SSH_FXF_EXCL | SSH_FXF_TRUNC))
            throw failure{SSH_FX_OP_UNSUPPORTED};
        auto create = creation::open_existing;
        switch (flags & (SSH_FXF_CREAT | SSH_FXF_EXCL | SSH_FXF_TRUNC)) {
        case 0: break;
        case SSH_FXF_CREAT | SSH_FXF_EXCL | SSH_FXF_TRUNC:
        case SSH_FXF_CREAT | SSH_FXF_EXCL: create = creation::only_if_not_exist; break;
        case SSH_FXF_CREAT:
        case SSH_FXF_CREAT | SSH_FXF_TRUNC: create = creation::if_needed; break;
        case SSH_FXF_TRUNC: create = creation::truncate_existing; break;
        default: throw failure{SSH_FX_OP_UNSUPPORTED};
        }
        if (!write && create != creation::open_existing)
            throw failure{SSH_FX_PERMISSION_DENIED};
        check_capacity();
        const io::path_handle &base = parent ? static_cast<const io::path_handle &>(parent->handle) : root;
        auto f = fs::open_file(base, path, write ? fs::access::write : fs::access::read,
                               create, writable_on_create);
        if (flags & SSH_FXF_TRUNC)
            f.truncate(0).value();
        if (flags & SSH_FXF_APPEND)
            f.set_append_only(true).value();
        auto key = std::to_string(++next);
        reply out(combined ? SSH_FXP_EXTENDED_REPLY : SSH_FXP_HANDLE, id);
        out.string(key);
        const auto extent = combined ? out.attributes(f) : 0;
        files.emplace(key, entry{std::move(f), flags, extent});
        return out;
    }

    reply space(input in, u32 id) {
        auto path = resolve_path(in.string());
        in.finish();
        auto target = fs::open_file(root, path, fs::access::inspect);
        reply out(SSH_FXP_EXTENDED_REPLY, id);
#ifdef _WIN32
        using want = io::statfs_t::want;
        io::statfs_t st(target, want::bsize | want::blocks | want::bfree | want::bavail);
        out.wide(st.f_bsize);
        out.wide(st.f_bsize);
        out.wide(st.f_blocks);
        out.wide(std::min(st.f_bfree, st.f_blocks));
        out.wide(st.f_bavail);
        for (int i = 0; i < 4; ++i)
            out.wide(0);
        out.wide(read_only ? 1 : 0);
        out.wide(255);
#else
        struct statvfs st{};
        if (fstatvfs(target.native_handle().fd, &st))
            throw std::system_error(errno, std::generic_category());
        out.wide(st.f_bsize);
        out.wide(st.f_frsize);
        out.wide(st.f_blocks);
        out.wide(st.f_bfree);
        out.wide(st.f_bavail);
        out.wide(st.f_files);
        out.wide(st.f_ffree);
        out.wide(st.f_favail);
        out.wide(st.f_fsid);
        out.wide((read_only || (st.f_flag & ST_RDONLY) ? 1 : 0) | (st.f_flag & ST_NOSUID ? 2 : 0));
        out.wide(st.f_namemax);
#endif
        return out;
    }

    reply lookup(input in, u32 id, u8 op) {
        auto path = resolve_path(in.string());
        in.finish();
        const bool resolve = op == SSH_FXP_REALPATH;
        auto mode = op == SSH_FXP_LSTAT ? fs::access::inspect_link : fs::access::inspect;
        auto target = fs::open_file(root, path, mode);
        reply out(resolve ? SSH_FXP_NAME : SSH_FXP_ATTRS, id);
        if (resolve) {
            auto name = path == "." ? u8"/" : u8"/" + path.generic_u8string();
            out.number(1);
            out.string({reinterpret_cast<const char *>(name.data()), name.size()});
            out.string({});
        }
        out.attributes(target);
        return out;
    }

    // Resolve once. Even if a concurrent rename replaces the path, every
    // mutation and the returned snapshot refer to the same opened object.
    reply set_attributes(input in, u32 id, bool by_handle, bool snapshot = false, u32 options = 0) {
        if (read_only)
            throw failure{SSH_FX_PERMISSION_DENIED};
        auto target = in.string();
        attribute_change change(in, options);
        const bool resize = change.flags & SSH_FILEXFER_ATTR_SIZE;
        auto apply = [&](file &f, bool writable_handle) {
            if ((options & update::shrink_only) && change.size >= f.maximum_extent().value())
                change.flags &= ~SSH_FILEXFER_ATTR_SIZE;
#ifdef _WIN32
            // A read handle may lack FILE_WRITE_ATTRIBUTES. Reopen the same
            // object so a rename cannot redirect the update to its replacement.
            auto handle = f.native_handle().h;
            box<void, decltype([](HANDLE h) { CloseHandle(h); })> attributes;
            if (!writable_handle) {
                handle = ReOpenFile(handle, FILE_READ_ATTRIBUTES | FILE_WRITE_ATTRIBUTES,
                                    FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE, 0);
                if (handle == INVALID_HANDLE_VALUE)
                    throw std::system_error(GetLastError(), std::system_category());
                attributes.reset(handle);
            }
            change.apply(handle);
#else
            (void)writable_handle;
            change.apply(f.native_handle().fd);
#endif
            if (!snapshot)
                return status(id);
            reply out(SSH_FXP_EXTENDED_REPLY, id);
            out.attributes(f);
            return out;
        };
        if (by_handle) {
            auto it = files.find(str(target));
            if (it == files.end())
                throw failure{SSH_FX_FAILURE};
            if (resize && !(it->second.access & SSH_FXF_WRITE))
                throw failure{SSH_FX_PERMISSION_DENIED};
            return apply(it->second.f, it->second.access & SSH_FXF_WRITE);
        }
        auto path = resolve_path(target);
        if (path.filename().empty() || path.filename() == ".")
            throw failure{SSH_FX_PERMISSION_DENIED};
        auto f = fs::open_file(root, path, resize ? fs::access::resize : fs::access::attributes);
        return apply(f, true);
    }

    reply mutate(input in, u8 op, u32 id, bool replace = false) {
        if (read_only)
            throw failure{SSH_FX_PERMISSION_DENIED};
        auto operand = [&] {
            auto path = resolve_path(in.string());
            if (path.filename().empty() || path.filename() == ".")
                throw failure{SSH_FX_PERMISSION_DENIED};
            return path.make_preferred();
        };
        auto path = operand();
        fs::path dest;
        if (op == SSH_FXP_RENAME)
            dest = operand();
        if (op == SSH_FXP_MKDIR) {
            auto flags = in.number();
            if (flags == SSH_FILEXFER_ATTR_PERMISSIONS)
                in.number();
            else if (flags)
                throw failure{SSH_FX_OP_UNSUPPORTED};
        }
        in.finish();
        if (op == SSH_FXP_RENAME)
            fs::rename(root, path, dest, replace);
        else if (op == SSH_FXP_MKDIR)
            fs::mkdir(root, path);
        else
            fs::remove(root, path, op == SSH_FXP_RMDIR);
        return status(id);
    }

    reply serve(input in, u8 op, u32 id) {
#ifndef _WIN32
        if (op == SSH_FXP_READLINK) {
            auto path = resolve_path(in.string());
            in.finish();
            str target(4096, 0);
            auto dir = fs::parent(root, path);
            auto n = readlinkat(dir.native_handle().fd, path.filename().c_str(), target.data(), target.size());
            if (n < 0)
                throw std::system_error(errno, std::generic_category());
            if (size_t(n) == target.size())
                throw failure{SSH_FX_FAILURE};
            target.resize(n);
            reply out(SSH_FXP_NAME, id);
            out.number(1);
            out.string(target);
            out.string({});
            out.number(0);
            return out;
        }
#endif
        if (op == SSH_FXP_STAT || op == SSH_FXP_LSTAT || op == SSH_FXP_REALPATH)
            return lookup(in, id, op);
        if (op == SSH_FXP_SETSTAT || op == SSH_FXP_FSETSTAT)
            return set_attributes(in, id, op == SSH_FXP_FSETSTAT);
        if (op == SSH_FXP_REMOVE || op == SSH_FXP_RMDIR || op == SSH_FXP_MKDIR || op == SSH_FXP_RENAME)
            return mutate(in, op, id);
        if (op == SSH_FXP_OPEN)
            return open(in, id, false);
        if (op == SSH_FXP_OPENDIR) {
            auto path = resolve_path(in.string());
            in.finish();
            check_capacity();
            auto h = fs::open_dir(root, path);
            auto key = std::to_string(++next);
            directories.try_emplace(key, std::move(h), exclude_tree && path == ".");
            reply out(SSH_FXP_HANDLE, id);
            out.string(key);
            return out;
        }
        if (op == SSH_FXP_EXTENDED) {
            auto ext = in.string();
            if (ext == mount_identity) {
                const auto point = in.string();
                in.finish();
                if (!link.announce(point))
                    throw failure{SSH_FX_BAD_MESSAGE};
                return reply(SSH_FXP_EXTENDED_REPLY, id);
            }
            if (ext == update_stat && !read_only) {
                const auto options = in.number();
                return set_attributes(in, id, options & update::handle, true, options);
            }
            if (ext == limits_extension) {
                in.finish();
                reply out(SSH_FXP_EXTENDED_REPLY, id);
                out.wide(max_packet);
                out.wide(transfer_block);
                out.wide(transfer_block);
                out.wide(max_handles);
                return out;
            }
            if (ext == directory_watch && watches) {
                auto name = in.string();
                auto remove = in.string();
                in.finish();
                if (!valid_export_path(name) || (!remove.empty() && !valid_export_path(remove)))
                    throw failure{SSH_FX_BAD_MESSAGE};
                auto dir = fs::open_dir(root, resolve_path(name));
                watches->replace(std::move(dir), str(name), remove);
                return status(id);
            }
            if (ext == match_digest) {
                auto path = resolve_path(in.string());
                auto digest = in.string();
                in.finish();
                if (digest.size() != 32)
                    throw failure{SSH_FX_BAD_MESSAGE};
                reply out(SSH_FXP_EXTENDED_REPLY, id);
                out.data.push_back(fs::match_sha256(root, path, digest) ? 1 : 0);
                return out;
            }
            if (ext == statvfs_ext)
                return space(in, id);
            if (ext == realpath_stat)
                return lookup(in, id, SSH_FXP_REALPATH);
            if (ext == posix_rename)
                return mutate(in, SSH_FXP_RENAME, id, true);
            if (ext == open_stat)
                return open(in, id, true);
            if (ext == open_at) {
                auto dir = directories.find(str(in.string()));
                if (dir == directories.end())
                    throw failure{SSH_FX_FAILURE};
                return open(in, id, true, &dir->second);
            }
            if (ext != fsync_ext)
                throw failure{SSH_FX_OP_UNSUPPORTED};
        }
        switch (op) {
        case SSH_FXP_READDIR: case SSH_FXP_CLOSE: case SSH_FXP_READ: case SSH_FXP_WRITE:
        case SSH_FXP_FSTAT: case SSH_FXP_EXTENDED: break;
        default: throw failure{SSH_FX_OP_UNSUPPORTED};
        }
        auto key = str(in.string());
        if (op == SSH_FXP_READDIR || op == SSH_FXP_CLOSE || op == SSH_FXP_FSTAT) {
            in.finish();
            if (auto dir = directories.find(key); dir != directories.end()) {
                if (op == SSH_FXP_READDIR)
                    return dir->second.read(id, markers);
                if (op == SSH_FXP_FSTAT) {
                    reply out(SSH_FXP_ATTRS, id);
                    out.attributes(dir->second.handle);
                    return out;
                }
                directories.erase(dir);
                return status(id);
            }
            if (op == SSH_FXP_READDIR)
                throw failure{SSH_FX_FAILURE};
        }
        auto it = files.find(key);
        if (it == files.end())
            throw failure{SSH_FX_FAILURE};
        auto &[f, access, extent_hint] = it->second;
        if (op == SSH_FXP_CLOSE) {
            in.finish();
            files.extract(it).mapped().f.close().value();
        } else if (op == SSH_FXP_FSTAT) {
            in.finish();
            reply out(SSH_FXP_ATTRS, id);
            extent_hint = out.attributes(f);
            return out;
        } else if (op == SSH_FXP_READ) {
            if (!(access & SSH_FXF_READ))
                throw failure{SSH_FX_PERMISSION_DENIED};
            auto offset = in.number<u64>();
            auto len = std::min(in.number(), max_packet - 9 - u32(markers));
            in.finish();
            reply out(SSH_FXP_DATA, id);
            constexpr auto payload = reply::body + sizeof(u32);
            // Include room for the final marker without reallocating a full block.
            out.data.resize(payload + len + usize(markers));
            auto n = f.read(offset, {{reinterpret_cast<io::byte *>(out.data.data() + payload), len}}).value();
            if (!n && len)
                return status(id, SSH_FX_EOF);
            out.data.resize(payload + n);
            out.set_count(u32(n));
            // A hint can suppress a size query, never assert EOF. Recheck the
            // same handle at the boundary so a later append stays visible.
            std::atomic_ref hint(extent_hint);
            if (markers && n && (n < len || offset + n >= hint.load(std::memory_order_relaxed))) {
                auto extent = f.maximum_extent();
                if (extent) {
                    hint.store(extent.value(), std::memory_order_relaxed);
                    if (offset + n >= extent.value())
                        out.data.push_back(1);
                }
            }
            return out;
        } else {
            if (!(access & SSH_FXF_WRITE))
                throw failure{SSH_FX_PERMISSION_DENIED};
            if (op == SSH_FXP_WRITE) {
                auto offset = in.number<u64>();
                const auto length = in.number();
                auto data = in.take(length & ~snappy_flag);
                in.finish();
                if (length & snappy_flag) {
                    if (!snappy)
                        throw failure{SSH_FX_BAD_MESSAGE};
                    if (decoded_write.empty())
                        decoded_write.resize(transfer_block);
                    const auto size = decompress_payload(data, decoded_write);
                    if (!size)
                        throw failure{SSH_FX_BAD_MESSAGE};
                    data = str_view(decoded_write).substr(0, size);
                }
                while (!data.empty()) {
                    auto n = f.write(offset, {{reinterpret_cast<const io::byte *>(data.data()), data.size()}}).value();
                    if (!n)
                        throw failure{SSH_FX_FAILURE};
                    data.remove_prefix(n);
                    offset += n;
                }
            } else {
                in.finish();
                f.barrier(file::barrier_kind::wait_all).value();
            }
        }
        return status(id);
    }

    reply dispatch(input in, u8 op, u32 id) try {
        return serve(in, op, id);
    } catch (failure e) {
        return status(id, e.code);
    } catch (const std::system_error &e) {
        auto code = e.code();
        return status(id, code == std::errc::no_such_file_or_directory ? SSH_FX_NO_SUCH_FILE :
                          code == std::errc::file_exists ? SSH_FX_FILE_ALREADY_EXISTS :
                          code == std::errc::permission_denied ? SSH_FX_PERMISSION_DENIED : SSH_FX_FAILURE);
    }

    int run(source mode = source::local) {
        std::array<counters, 256> totals{};
        fs::parallel_reads reads;
        bool ready = false;
        str packet;
        u32 size;
        while (link.read(reinterpret_cast<char *>(&size), 4)) {
            size = std::byteswap(size);
            if (size < 5 || size > max_packet)
                return 1;
            packet.resize(size);
            if (!link.read(packet.data(), size))
                return 1;
            input in{packet};
            auto op = in.number<u8>();
            auto id = in.number();
            if (!ready) {
                if (op != SSH_FXP_INIT || id < 3)
                    return 1;
                reply version(SSH_FXP_VERSION, 3);
                negotiate(in, version, mode);
                for (auto ext : {open_stat, open_at, fsync_ext, realpath_stat, posix_rename, match_digest, limits_extension}) {
                    version.string(ext);
                    version.string("1");
                }
                if (!read_only) {
                    version.string(update_stat);
                    version.string("1");
                }
                version.string(statvfs_ext);
                version.string("2");
                version.send(link);
                ready = true;
                continue;
            }
            auto *count = stats ? &totals[op] : nullptr;
            // An exported handle is a decimal u64. Never queue a large
            // malformed packet or retain a view into the next input frame.
            if (op == SSH_FXP_READ && in.data.size() <= 4 + 20 + 8 + 4) {
                reads.submit([this, body = str(in.data), id, count, size] {
                    dispatch(input{body}, SSH_FXP_READ, id).send(link, count, size, snappy);
                });
                continue;
            }
            reads.drain();
            dispatch(in, op, id).send(link, count, size, snappy);
        }
        reads.drain();
        if (stats) {
            for (size_t op = 0; op < totals.size(); ++op) {
                const auto &c = totals[op];
                if (c.requests)
                    std::clog << "sftp op=" << op << " requests=" << c.requests
                              << " received=" << c.received << " sent=" << c.sent
                              << " errors=" << c.errors << '\n';
            }
        }
        watches.reset();
        return link.finish();
    }
};
} // namespace

#ifdef _WIN32
int wmain(int argc, wchar_t **argv) try {
#else
int main(int argc, char **argv) try {
#endif
    vec<str> arguments;
    vec<const char *> pointers;
    for (int i = 0; i < argc; ++i) {
        auto bytes = fs::path(argv[i]).u8string();
        arguments.emplace_back(reinterpret_cast<const char *>(bytes.data()), bytes.size());
    }
    for (const auto &arg : arguments)
        pointers.push_back(arg.c_str());
    pointers.push_back(nullptr);
    cxxopts::Options options("ssho-export", "Export a directory over SSH or stdio");
    options.add_options()("h,help", "Show help")
        ("root", "Local export directory", cxxopts::value<str>())
        ("read-only", "Disable writes and deletion")
        ("stats", "Report counters on stderr")
        ("exclude-mount-tree", "Hide mount and management directories")
        ("cwd", "Initial relative directory", cxxopts::value<str>())
        ("managed", "Stop when the daemon closes stdin");
    options.parse_positional({"root"});
    add_ssh_options(options);
    auto args = options.parse(argc, pointers.data());
    if (args.count("help")) {
        std::cout << options.help() << '\n';
        return 0;
    }
    if (!args.unmatched().empty() || (argc > 1 && !args.count("root")))
        throw std::invalid_argument("Expected a local export root");
    const bool reverse = args.count("ssh-host");
    for (const auto &arg : args.arguments()) {
        if (args.count(arg.key()) > 1 && arg.key() != "known-hosts" && arg.key() != "identity-file")
            throw std::invalid_argument("Duplicate --" + arg.key());
        if (!reverse && arg.key() != "root" && arg.key() != "read-only" && arg.key() != "stats" &&
            arg.key() != "exclude-mount-tree" && arg.key() != "cwd")
            throw std::invalid_argument("Unexpected stream option --" + arg.key());
    }
    bool read_only = args["read-only"].as<bool>(), stats = args["stats"].as<bool>();
    bool exclude_tree = args["exclude-mount-tree"].as<bool>();
    fs::path cwd;
    if (args.count("cwd")) {
        try {
            cwd = relative_path(args["cwd"].as<str>()).lexically_normal();
        } catch (failure) {
            throw std::invalid_argument("Invalid working directory");
        }
    }
    if (cwd == ".")
        cwd.clear();
    if (exclude_tree && !cwd.empty())
        throw std::invalid_argument("Filtered exports require the root working directory");
#ifdef _WIN32
    _setmode(_fileno(stdin), _O_BINARY);
    _setmode(_fileno(stdout), _O_BINARY);
#else
    umask(0077);
#endif
    std::ios::sync_with_stdio(false);
    std::cin.tie(nullptr);
    std::cout.exceptions(std::ios::badbit | std::ios::failbit);
    export_link stream;
    if (argc == 1) {
        session server{{}, true, {}, false, false, stream};
        return server.run(session::source::direct);
    }
    auto name = args["root"].as<str>();
    if (name.empty())
        throw std::invalid_argument("Empty export root");
    fs::path path(std::u8string_view(reinterpret_cast<const char8_t *>(name.data()), name.size()));
    auto root = io::path_handle::path(path).value();
    if (!cwd.empty())
        fs::open_dir(root, cwd);
    if (!reverse) {
        session server{std::move(root), read_only, std::move(cwd), stats, exclude_tree, stream};
        return server.run();
    }
    ssh_options client;
    parse_ssh(client, args);
    client.reconnect = false;
    initialize_network();
    return with_ssh(client, [&](auto &, auto &, ssh_session ssh, bool &) {
        const bool managed = args["managed"].as<bool>();
        auto channel = execute(ssh, managed ? "ssho service mount" : "ssho-mount");
        export_link peer(channel.get(), managed);
        if (managed) {
            // Forward the daemon's bounded registration frame before the SFTP exchange.
            str frame(4, 0);
            if (!stream.read(frame.data(), 4))
                throw std::runtime_error("Missing mount registration");
            const auto length = load_uint<u32>(frame.data());
            if (!length || length > 8192)
                throw std::runtime_error("Invalid mount registration length");
            frame.resize(4 + length);
            if (!stream.read(frame.data() + 4, length))
                throw std::runtime_error("Missing mount registration body");
            peer.write(frame);
        }
        session server{std::move(root), read_only, std::move(cwd), stats, exclude_tree, peer};
        return server.run(session::source::reverse);
    });
} catch (failure) {
    std::cerr << "Malformed SFTP request\n";
    return 1;
} catch (const std::exception &e) {
    std::cerr << e.what() << '\n';
    return 1;
}
