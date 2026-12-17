// Experimental SFTP v3 file service over an already authenticated stdio stream.
#include <llfio/llfio.hpp>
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
namespace io = LLFIO_V2_NAMESPACE;
using file = io::file_handle;
constexpr std::string_view realpath_stat = "realpath-stat@jay-waves.github.io";
constexpr std::string_view statvfs_ext = "statvfs@openssh.com";
constexpr std::string_view posix_rename = "posix-rename@openssh.com";
constexpr std::string_view open_at = "open-at@jay-waves.github.io";
constexpr std::string_view open_stat = "open-stat@jay-waves.github.io";
constexpr std::string_view fsync_ext = "fsync@openssh.com";
constexpr uint32_t max_packet = 1024 * 1024;
static_assert(std::endian::native == std::endian::little);

struct failure { uint32_t code; };

struct input {
    std::string_view data;
    std::string_view take(size_t n) {
        if (n > data.size())
            throw failure{SSH_FX_BAD_MESSAGE};
        auto part = data.substr(0, n);
        data.remove_prefix(n);
        return part;
    }
    template<class T = uint32_t> T number() {
        T n;
        std::memcpy(&n, take(sizeof n).data(), sizeof n);
        return std::byteswap(n);
    }
    std::string_view string() { return take(number()); }
    void finish() const {
        if (!data.empty())
            throw failure{SSH_FX_BAD_MESSAGE};
    }
};

#ifdef _WIN32
uint32_t windows_mode(DWORD attributes) {
    if (attributes & FILE_ATTRIBUTE_DIRECTORY)
        return 0040777;
    return attributes & FILE_ATTRIBUTE_READONLY ? 0100444 : 0100666;
}
#endif

struct attribute_change {
    uint32_t flags, mode{}, atime{}, mtime{};
    uint64_t size{};

    explicit attribute_change(input in) : flags(in.number()) {
        // Decode the entire packet before the first mutation.
        if (flags & ~(SSH_FILEXFER_ATTR_SIZE | SSH_FILEXFER_ATTR_PERMISSIONS | SSH_FILEXFER_ATTR_ACMODTIME))
            throw failure{SSH_FX_OP_UNSUPPORTED};
        if (flags & SSH_FILEXFER_ATTR_SIZE) {
            size = in.number<uint64_t>();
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
        if (flags & SSH_FILEXFER_ATTR_PERMISSIONS) {
            if (!GetFileInformationByHandleEx(handle, FileBasicInfo, &info, sizeof info))
                throw std::system_error(GetLastError(), std::system_category());
            DWORD attrs = info.FileAttributes;
            info = {};
            if (!(attrs & FILE_ATTRIBUTE_DIRECTORY)) {
                attrs &= ~(FILE_ATTRIBUTE_NORMAL | FILE_ATTRIBUTE_READONLY);
                if (!(mode & 0222))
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
            info.LastAccessTime.QuadPart = (atime + 11644473600LL) * 10000000;
            info.LastWriteTime.QuadPart = (mtime + 11644473600LL) * 10000000;
        }
        if ((info.FileAttributes || (flags & SSH_FILEXFER_ATTR_ACMODTIME)) &&
            !SetFileInformationByHandle(handle, FileBasicInfo, &info, sizeof info))
            throw std::system_error(GetLastError(), std::system_category());
    }
#else
    void apply(int fd, const char *path = nullptr) const {
        if (flags & SSH_FILEXFER_ATTR_SIZE) {
            if (ftruncate(fd, off_t(size)))
                throw std::system_error(errno, std::generic_category());
        }
        if (flags & SSH_FILEXFER_ATTR_PERMISSIONS) {
            if (path ? fchmodat(fd, path, mode, 0) : fchmod(fd, mode))
                throw std::system_error(errno, std::generic_category());
        }
        if (flags & SSH_FILEXFER_ATTR_ACMODTIME) {
            const timespec times[] = {{atime, 0}, {mtime, 0}};
            if (path ? utimensat(fd, path, times, 0) : futimens(fd, times))
                throw std::system_error(errno, std::generic_category());
        }
    }
#endif
};

struct reply {
    bool error{};
    std::string data;
    reply(uint8_t type, uint32_t id) : data(1, char(type)) { number(id); }
    void number(uint32_t n) {
        n = std::byteswap(n);
        data.append(reinterpret_cast<const char *>(&n), sizeof n);
    }
    void wide(uint64_t n) {
        number(uint32_t(n >> 32));
        number(uint32_t(n));
    }
    void string(std::string_view s) {
        number(uint32_t(s.size()));
        data.append(s);
    }
    void attributes(uint64_t size, uint32_t mode, uint32_t atime, uint32_t mtime) {
        number(SSH_FILEXFER_ATTR_SIZE | SSH_FILEXFER_ATTR_PERMISSIONS | SSH_FILEXFER_ATTR_ACMODTIME);
        number(uint32_t(size >> 32));
        number(uint32_t(size));
        number(mode);
        number(atime);
        number(mtime);
    }
    void attributes(const io::handle &f) {
        using want = io::stat_t::want;
        io::stat_t st(f, want::type | want::size | want::perms | want::atim | want::mtim);
        bool dir = st.st_type == std::filesystem::file_type::directory;
        if (!dir && st.st_type != std::filesystem::file_type::regular)
            throw failure{SSH_FX_OP_UNSUPPORTED};
#ifdef _WIN32
        FILE_BASIC_INFO info{};
        if (!GetFileInformationByHandleEx(f.native_handle().h, FileBasicInfo, &info, sizeof info))
            throw std::system_error(GetLastError(), std::system_category());
        uint32_t mode = windows_mode(info.FileAttributes);
#else
        uint32_t mode = (dir ? 0040000 : 0100000) | (uint32_t(st.st_perms) & 0777);
#endif
        using namespace std::chrono;
        attributes(st.st_size, mode, uint32_t(duration_cast<seconds>(st.st_atim.time_since_epoch()).count()),
                   uint32_t(duration_cast<seconds>(st.st_mtim.time_since_epoch()).count()));
    }
    void send() const {
        auto len = std::byteswap(uint32_t(data.size()));
        std::cout.write(reinterpret_cast<const char *>(&len), 4).write(data.data(), data.size()).flush();
    }
};

reply status(uint32_t id, uint32_t code = SSH_FX_OK) {
    reply out(SSH_FXP_STATUS, id);
    out.error = code != SSH_FX_OK && code != SSH_FX_EOF;
    out.number(code);
    out.string({});
    out.string({});
    return out;
}

std::filesystem::path relative_path(std::string_view name) {
    if (name.starts_with('/'))
        name.remove_prefix(1);
    if (name.empty())
        name = ".";
    if (name.find_first_of("\\:") != name.npos || name.contains('\0'))
        throw failure{SSH_FX_PERMISSION_DENIED};
    std::filesystem::path path(std::u8string_view(
        reinterpret_cast<const char8_t *>(name.data()), name.size()));
    if (path.has_root_path() || std::ranges::find(path, "..") != path.end())
        throw failure{SSH_FX_PERMISSION_DENIED};

    return path;
}

struct directory {
    io::directory_handle handle;
#ifndef _WIN32
    struct closer { void operator()(DIR *d) const { closedir(d); } };
    std::unique_ptr<DIR, closer> stream;
#endif

    explicit directory(io::directory_handle h) : handle(std::move(h)) {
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
    reply read(uint32_t id) {
        reply out(SSH_FXP_NAME, id);
        out.number(0);
        uint32_t count = 0;
#ifdef _WIN32
        // A single kernel batch including names, sizes and timestamps fits a 34K v3 reply.
        alignas(FILE_FULL_DIR_INFO) std::byte buffer[8192];
        while (!count) {
            if (!GetFileInformationByHandleEx(handle.native_handle().h, FileFullDirectoryInfo,
                                              buffer, sizeof buffer)) {
                if (GetLastError() == ERROR_NO_MORE_FILES)
                    break;
                throw failure{SSH_FX_FAILURE};
            }
            auto *p = buffer;
            for (;;) {
                const auto &item = *reinterpret_cast<const FILE_FULL_DIR_INFO *>(p);
                std::wstring_view name(item.FileName, item.FileNameLength / sizeof(wchar_t));
                if (name != L"." && name != L".." && !(item.FileAttributes & FILE_ATTRIBUTE_REPARSE_POINT)) {
                    auto utf8 = std::filesystem::path(name).u8string();
                    out.string({reinterpret_cast<const char *>(utf8.data()), utf8.size()});
                    out.string({});
                    auto seconds = [](LARGE_INTEGER t) { return uint32_t(t.QuadPart / 10000000 - 11644473600LL); };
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
        while (out.data.size() < 32 * 1024) {
            errno = 0;
            auto *item = readdir(stream.get());
            if (!item) {
                if (errno)
                    throw failure{SSH_FX_FAILURE};
                break;
            }
            std::string_view name(item->d_name);
            if (name == "." || name == "..")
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
            out.attributes(st.st_size, st.st_mode, uint32_t(st.st_atim.tv_sec), uint32_t(st.st_mtim.tv_sec));
            ++count;
        }
#endif
        if (!count)
            return status(id, SSH_FX_EOF);
        auto n = std::byteswap(count);
        std::memcpy(out.data.data() + 5, &n, 4);
        return out;
    }
};

struct session {
    io::path_handle root;
    bool read_only;
    std::filesystem::path cwd;
    bool stats;

    std::filesystem::path resolve_path(std::string_view name) const {
        auto path = relative_path(name);
        if (cwd.empty() || name.starts_with('/'))
            return path;
        return path == "." ? cwd : cwd / path;
    }

    struct entry {
        file f;
        uint32_t access;
    };
    // One stream owner executes requests in wire order, including close.
    std::unordered_map<std::string, entry> files;
    std::unordered_map<std::string, directory> directories;
    uint64_t next = 0;

    void check_capacity() const {
        if (files.size() + directories.size() >= 1024)
            throw failure{SSH_FX_FAILURE};
    }

    reply open(input in, uint32_t id, bool combined, const io::path_handle *parent = nullptr) {
        auto name = in.string();
        uint32_t flags = SSH_FXF_READ;
        if (!combined) {
            flags = in.number();
            auto attrs = in.number();
            if (attrs == SSH_FILEXFER_ATTR_PERMISSIONS)
                in.number(); // Creation uses the account's private default.
            else if (attrs)
                throw failure{SSH_FX_OP_UNSUPPORTED};
        }
        in.finish();
        auto path = parent ? relative_path(name) : resolve_path(name);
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
        auto f = io::file(parent ? *parent : root, path, write ? file::mode::write : file::mode::read, create).value();
        // LLFIO always_new replaces the inode. Truncate the opened object instead,
        // preserving other handles and hard links without a second path lookup.
        if (create == creation::if_needed && (flags & SSH_FXF_TRUNC))
            f.truncate(0).value();
        if (flags & SSH_FXF_APPEND)
            f.set_append_only(true).value();
        auto key = std::to_string(++next);
        reply out(combined ? SSH_FXP_EXTENDED_REPLY : SSH_FXP_HANDLE, id);
        out.string(key);
        if (combined)
            out.attributes(f);
        files.emplace(key, entry{std::move(f), flags});
        return out;
    }

    std::filesystem::path base_path() const {
#ifdef _WIN32
        std::wstring base(32768, L'\0');
        auto n = GetFinalPathNameByHandleW(root.native_handle().h, base.data(), DWORD(base.size()), 0);
        if (!n || n >= base.size())
            throw failure{SSH_FX_FAILURE};
        base.resize(n);
        return std::filesystem::path(std::move(base));
#else
        auto path = root.current_path().value();
        if (path.empty())
            throw failure{SSH_FX_FAILURE};
        return path;
#endif
    }

    reply space(input in, uint32_t id) {
        auto path = resolve_path(in.string());
        in.finish();
        auto target = base_path();
        if (path != ".")
            target /= path.make_preferred();
        reply out(SSH_FXP_EXTENDED_REPLY, id);
#ifdef _WIN32
        auto attrs = GetFileAttributesW(target.c_str());
        if (attrs == INVALID_FILE_ATTRIBUTES)
            throw std::system_error(GetLastError(), std::system_category());
        if (!(attrs & FILE_ATTRIBUTE_DIRECTORY))
            target = target.parent_path();
        ULARGE_INTEGER available{}, total{}, free{};
        if (!GetDiskFreeSpaceExW(target.c_str(), &available, &total, &free))
            throw std::system_error(GetLastError(), std::system_category());
        // Byte units preserve the caller's quota without rounding.
        out.wide(1);
        out.wide(1);
        out.wide(total.QuadPart);
        out.wide(free.QuadPart);
        out.wide(available.QuadPart);
        for (int i = 0; i < 4; ++i)
            out.wide(0);
        out.wide(read_only ? 1 : 0);
        out.wide(255);
#else
        struct statvfs st{};
        if (statvfs(target.c_str(), &st))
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

    reply lookup(input in, uint32_t id, bool resolve, bool follow) {
        auto path = resolve_path(in.string()).lexically_normal();
        in.finish();
        reply out(resolve ? SSH_FXP_NAME : SSH_FXP_ATTRS, id);
        if (resolve) {
            auto base = std::filesystem::canonical(base_path());
            path = std::filesystem::canonical(base / path).lexically_relative(base);
            if (path.empty() || *path.begin() == "..")
                throw failure{SSH_FX_PERMISSION_DENIED};
            auto name = path == "." ? u8"/" : u8"/" + path.generic_u8string();
            out.number(1);
            out.string({reinterpret_cast<const char *>(name.data()), name.size()});
            out.string({});
        }
#ifdef _WIN32
        auto target = base_path();
        if (path != ".")
            target /= path.make_preferred();
        WIN32_FILE_ATTRIBUTE_DATA st{};
        if (!GetFileAttributesExW(target.c_str(), GetFileExInfoStandard, &st))
            throw std::system_error(GetLastError(), std::system_category());
        if (st.dwFileAttributes & FILE_ATTRIBUTE_REPARSE_POINT)
            throw failure{SSH_FX_OP_UNSUPPORTED};
        auto seconds = [](FILETIME t) {
            auto ticks = (uint64_t(t.dwHighDateTime) << 32) | t.dwLowDateTime;
            return uint32_t(ticks / 10000000 - 11644473600LL);
        };
        out.attributes((uint64_t(st.nFileSizeHigh) << 32) | st.nFileSizeLow,
                       windows_mode(st.dwFileAttributes),
                       seconds(st.ftLastAccessTime), seconds(st.ftLastWriteTime));
#else
        struct stat st{};
        if (fstatat(root.native_handle().fd, path.c_str(), &st, follow ? 0 : AT_SYMLINK_NOFOLLOW))
            throw std::system_error(errno, std::generic_category());
        if (!S_ISREG(st.st_mode) && !S_ISDIR(st.st_mode) && !S_ISLNK(st.st_mode))
            throw failure{SSH_FX_OP_UNSUPPORTED};
        out.attributes(st.st_size, st.st_mode, uint32_t(st.st_atim.tv_sec), uint32_t(st.st_mtim.tv_sec));
#endif
        return out;
    }

    reply mutate(input in, uint8_t op, uint32_t id, bool replace = false) {
        if (read_only)
            throw failure{SSH_FX_PERMISSION_DENIED};
        auto operand = [&] {
            auto path = resolve_path(in.string());
            if (path.filename().empty() || path.filename() == ".")
                throw failure{SSH_FX_PERMISSION_DENIED};
            return path.make_preferred();
        };
        auto path = operand();
        if (op == SSH_FXP_SETSTAT) {
            attribute_change change(in);
#ifdef _WIN32
            DWORD access = FILE_READ_ATTRIBUTES | FILE_WRITE_ATTRIBUTES;
            if (change.flags & SSH_FILEXFER_ATTR_SIZE)
                access |= FILE_WRITE_DATA;
            HANDLE h = CreateFileW((base_path() / path).c_str(), access,
                                   FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE,
                                   nullptr, OPEN_EXISTING, FILE_FLAG_BACKUP_SEMANTICS, nullptr);
            if (h == INVALID_HANDLE_VALUE)
                throw std::system_error(GetLastError(), std::system_category());
            std::unique_ptr<void, decltype(&CloseHandle)> owner(h, CloseHandle);
            change.apply(h);
#else
            if (change.flags & SSH_FILEXFER_ATTR_SIZE) {
                auto f = io::file(root, path, file::mode::write, file::creation::open_existing).value();
                change.apply(f.native_handle().fd);
            } else {
                change.apply(root.native_handle().fd, path.c_str());
            }
#endif
            return status(id);
        }
        std::filesystem::path dest;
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
#ifdef _WIN32
        auto base = base_path();
        auto target = base / path;
        BOOL ok;
        if (op == SSH_FXP_RENAME)
            ok = MoveFileExW(target.c_str(), (base / dest).c_str(), replace ? MOVEFILE_REPLACE_EXISTING : 0);
        else if (op == SSH_FXP_MKDIR)
            ok = CreateDirectoryW(target.c_str(), nullptr);
        else
            ok = op == SSH_FXP_RMDIR ? RemoveDirectoryW(target.c_str()) : DeleteFileW(target.c_str());
        if (!ok)
            throw std::system_error(GetLastError(), std::system_category());
#else
        const int fd = root.native_handle().fd;
        int rc;
        if (op == SSH_FXP_RENAME)
            rc = renameat2(fd, path.c_str(), fd, dest.c_str(), replace ? 0 : RENAME_NOREPLACE);
        else if (op == SSH_FXP_MKDIR)
            rc = mkdirat(fd, path.c_str(), 0700);
        else
            rc = unlinkat(fd, path.c_str(), op == SSH_FXP_RMDIR ? AT_REMOVEDIR : 0);
        if (rc)
            throw std::system_error(errno, std::generic_category());
#endif
        return status(id);
    }

    reply serve(input in, uint8_t op, uint32_t id) {
#ifndef _WIN32
        if (op == SSH_FXP_READLINK) {
            auto path = resolve_path(in.string());
            in.finish();
            std::string target(4096, 0);
            auto n = readlinkat(root.native_handle().fd, path.c_str(), target.data(), target.size());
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
            return lookup(in, id, op == SSH_FXP_REALPATH, op != SSH_FXP_LSTAT);
        if (op == SSH_FXP_REMOVE || op == SSH_FXP_RMDIR || op == SSH_FXP_MKDIR ||
            op == SSH_FXP_RENAME || op == SSH_FXP_SETSTAT)
            return mutate(in, op, id);
        if (op == SSH_FXP_OPEN)
            return open(in, id, false);
        if (op == SSH_FXP_OPENDIR) {
            auto path = resolve_path(in.string());
            in.finish();
            check_capacity();
#ifdef _WIN32
            // NtCreateFile reopens the base directory with an empty relative name.
            if (path == ".")
                path.clear();
#endif
            auto h = io::directory_handle::directory(root, path).value();
            auto key = std::to_string(++next);
            directories.try_emplace(key, std::move(h));
            reply out(SSH_FXP_HANDLE, id);
            out.string(key);
            return out;
        }
        if (op == SSH_FXP_EXTENDED) {
            auto ext = in.string();
            if (ext == statvfs_ext)
                return space(in, id);
            if (ext == realpath_stat)
                return lookup(in, id, true, true);
            if (ext == posix_rename)
                return mutate(in, SSH_FXP_RENAME, id, true);
            if (ext == open_stat)
                return open(in, id, true);
            if (ext == open_at) {
                auto dir = directories.find(std::string(in.string()));
                if (dir == directories.end())
                    throw failure{SSH_FX_FAILURE};
                return open(in, id, true, &dir->second.handle);
            }
            if (ext != fsync_ext)
                throw failure{SSH_FX_OP_UNSUPPORTED};
        }
        switch (op) {
        case SSH_FXP_READDIR: case SSH_FXP_CLOSE: case SSH_FXP_READ: case SSH_FXP_WRITE:
        case SSH_FXP_FSTAT: case SSH_FXP_FSETSTAT: case SSH_FXP_EXTENDED: break;
        default: throw failure{SSH_FX_OP_UNSUPPORTED};
        }
        auto key = std::string(in.string());
        if (op == SSH_FXP_READDIR || op == SSH_FXP_CLOSE || op == SSH_FXP_FSTAT) {
            in.finish();
            if (auto dir = directories.find(key); dir != directories.end()) {
                if (op == SSH_FXP_READDIR)
                    return dir->second.read(id);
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
        auto &[f, access] = it->second;
        if (op == SSH_FXP_CLOSE) {
            in.finish();
            files.extract(it).mapped().f.close().value();
        } else if (op == SSH_FXP_FSTAT) {
            in.finish();
            reply out(SSH_FXP_ATTRS, id);
            out.attributes(f);
            return out;
        } else if (op == SSH_FXP_READ) {
            if (!(access & SSH_FXF_READ))
                throw failure{SSH_FX_PERMISSION_DENIED};
            auto offset = in.number<uint64_t>();
            auto len = std::min(in.number(), max_packet - 9);
            in.finish();
            reply out(SSH_FXP_DATA, id);
            out.data.resize(9 + len);
            auto n = f.read(offset, {{reinterpret_cast<io::byte *>(out.data.data() + 9), len}}).value();
            if (!n && len)
                return status(id, SSH_FX_EOF);
            out.data.resize(9 + n);
            auto size = std::byteswap(uint32_t(n));
            std::memcpy(out.data.data() + 5, &size, 4);
            return out;
        } else {
            if (!(access & SSH_FXF_WRITE) && op != SSH_FXP_FSETSTAT)
                throw failure{SSH_FX_PERMISSION_DENIED};
            if (op == SSH_FXP_WRITE) {
                auto offset = in.number<uint64_t>();
                auto data = in.string();
                in.finish();
                while (!data.empty()) {
                    auto n = f.write(offset, {{reinterpret_cast<const io::byte *>(data.data()), data.size()}}).value();
                    if (!n)
                        throw failure{SSH_FX_FAILURE};
                    data.remove_prefix(n);
                    offset += n;
                }
            } else if (op == SSH_FXP_FSETSTAT) {
                attribute_change change(in);
                if (read_only || ((change.flags & SSH_FILEXFER_ATTR_SIZE) && !(access & SSH_FXF_WRITE)))
                    throw failure{SSH_FX_PERMISSION_DENIED};
#ifdef _WIN32
                change.apply(f.native_handle().h);
#else
                change.apply(f.native_handle().fd);
#endif
            } else {
                in.finish();
                f.barrier(file::barrier_kind::wait_all).value();
            }
        }
        return status(id);
    }

    reply dispatch(input in, uint8_t op, uint32_t id) try {
        return serve(in, op, id);
    } catch (failure e) {
        return status(id, e.code);
    } catch (const std::system_error &e) {
        auto code = e.code();
        return status(id, code == std::errc::no_such_file_or_directory ? SSH_FX_NO_SUCH_FILE :
                          code == std::errc::file_exists ? SSH_FX_FILE_ALREADY_EXISTS :
                          code == std::errc::permission_denied ? SSH_FX_PERMISSION_DENIED : SSH_FX_FAILURE);
    }

    int run() {
        struct counters {
            uint64_t requests{}, received{}, sent{}, errors{};
        };
        std::array<counters, 256> totals{};
        bool ready = false;
        std::string packet;
        uint32_t size;
        while (std::cin.read(reinterpret_cast<char *>(&size), 4)) {
            size = std::byteswap(size);
            if (size < 5 || size > max_packet)
                return 1;
            packet.resize(size);
            if (!std::cin.read(packet.data(), size))
                return 1;
            input in{packet};
            auto op = in.number<uint8_t>();
            auto id = in.number();
            if (!ready) {
                if (op != SSH_FXP_INIT || id < 3)
                    return 1;
                reply version(SSH_FXP_VERSION, 3);
                for (auto ext : {open_stat, open_at, fsync_ext, realpath_stat, posix_rename}) {
                    version.string(ext);
                    version.string("1");
                }
                version.string(statvfs_ext);
                version.string("2");
                version.send();
                ready = true;
                continue;
            }
            auto out = dispatch(in, op, id);
            out.send();
            if (stats) {
                auto &count = totals[op];
                ++count.requests;
                count.received += size + 4;
                count.sent += out.data.size() + 4;
                count.errors += out.error;
            }
        }
        if (stats) {
            for (size_t op = 0; op < totals.size(); ++op) {
                const auto &c = totals[op];
                if (c.requests)
                    std::clog << "sftp op=" << op << " requests=" << c.requests
                              << " received=" << c.received << " sent=" << c.sent
                              << " errors=" << c.errors << '\n';
            }
        }
        return std::cin.eof() && !std::cin.gcount() ? 0 : 1;
    }
};
} // namespace

#ifdef _WIN32
int wmain(int argc, wchar_t **argv) try {
#else
int main(int argc, char **argv) try {
#endif
    bool read_only = false, stats = false;
    std::filesystem::path cwd;
    for (int i = 2; i < argc; ++i) {
        std::filesystem::path option(argv[i]);
        if (option == "--read-only")
            read_only = true;
        else if (option == "--stats")
            stats = true;
        else if (option == "--cwd" && i + 1 < argc) {
            auto name = std::filesystem::path(argv[++i]).generic_u8string();
            try {
                cwd = relative_path({reinterpret_cast<const char *>(name.data()), name.size()}).lexically_normal();
            } catch (failure) {
                std::cerr << "Invalid working directory\n";
                return 2;
            }
        } else {
            std::cerr << "Invalid server option\n";
            return 2;
        }
    }
    if (argc < 2) {
        std::cerr << "Usage: ssho-export TRUSTED_ROOT [--read-only] [--cwd PATH] [--stats]\n";
        return 2;
    }
    if (cwd == ".")
        cwd.clear();
    if (!cwd.empty() && !std::filesystem::is_directory(std::filesystem::path(argv[1]) / cwd))
        throw std::runtime_error("Working directory is not a directory");
#ifdef _WIN32
    _setmode(_fileno(stdin), _O_BINARY);
    _setmode(_fileno(stdout), _O_BINARY);
#else
    umask(0077);
#endif
    std::ios::sync_with_stdio(false);
    std::cin.tie(nullptr);
    std::cout.exceptions(std::ios::badbit | std::ios::failbit);
    return session{io::path_handle::path(argv[1]).value(), read_only, std::move(cwd), stats}.run();
} catch (const std::exception &e) {
    std::cerr << e.what() << '\n';
    return 1;
}
