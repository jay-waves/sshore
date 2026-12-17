// Experimental SFTP v3 file service over an already authenticated stdio stream.
#include <llfio/llfio.hpp>
#include <libssh/sftp.h>
#include <algorithm>
#include <bit>
#include <chrono>
#include <filesystem>
#include <cstring>
#include <iostream>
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
#endif

namespace {
namespace io = LLFIO_V2_NAMESPACE;
using file = io::file_handle;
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

struct reply {
    std::string data;
    reply(uint8_t type, uint32_t id) : data(1, char(type)) { number(id); }
    void number(uint32_t n) {
        n = std::byteswap(n);
        data.append(reinterpret_cast<const char *>(&n), sizeof n);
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
        uint32_t mode = dir ? 0040777 : 0100666;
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
                                   item.FileAttributes & FILE_ATTRIBUTE_DIRECTORY ? 0040777 : 0100666,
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
            if (!S_ISREG(st.st_mode) && !S_ISDIR(st.st_mode))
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

    reply open(input in, uint32_t id, bool combined, const io::path_handle &base) {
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
        auto path = relative_path(name);
        using creation = file::creation;
        bool write = flags & SSH_FXF_WRITE;
        if (write && read_only)
            throw failure{SSH_FX_PERMISSION_DENIED};
        if (!(flags & (SSH_FXF_READ | SSH_FXF_WRITE)) ||
            flags & ~(SSH_FXF_READ | SSH_FXF_WRITE | SSH_FXF_CREAT | SSH_FXF_EXCL | SSH_FXF_TRUNC))
            throw failure{SSH_FX_OP_UNSUPPORTED};
        auto create = creation::open_existing;
        switch (flags & (SSH_FXF_CREAT | SSH_FXF_EXCL | SSH_FXF_TRUNC)) {
        case 0: break;
        case SSH_FXF_CREAT | SSH_FXF_EXCL: create = creation::only_if_not_exist; break;
        case SSH_FXF_CREAT:
        case SSH_FXF_CREAT | SSH_FXF_TRUNC: create = creation::if_needed; break;
        case SSH_FXF_TRUNC: create = creation::truncate_existing; break;
        default: throw failure{SSH_FX_OP_UNSUPPORTED};
        }
        if (!write && create != creation::open_existing)
            throw failure{SSH_FX_PERMISSION_DENIED};
        check_capacity();
        auto f = io::file(base, path, write ? file::mode::write : file::mode::read, create).value();
        // LLFIO always_new replaces the inode. Truncate the opened object instead,
        // preserving other handles and hard links without a second path lookup.
        if (create == creation::if_needed && (flags & SSH_FXF_TRUNC))
            f.truncate(0).value();
        auto key = std::to_string(++next);
        reply out(combined ? SSH_FXP_EXTENDED_REPLY : SSH_FXP_HANDLE, id);
        out.string(key);
        if (combined)
            out.attributes(f);
        files.emplace(key, entry{std::move(f), flags});
        return out;
    }

    reply serve(input in, uint8_t op, uint32_t id) {
        if (op == SSH_FXP_REMOVE || op == SSH_FXP_RMDIR) {
            auto path = relative_path(in.string());
            in.finish();
            if (read_only || path.filename().empty() || path.filename() == ".")
                throw failure{SSH_FX_PERMISSION_DENIED};
            // Let the OS enforce the requested type without a preliminary stat.
            const bool dir = op == SSH_FXP_RMDIR;
#ifdef _WIN32
            std::wstring base(32768, L'\0');
            auto n = GetFinalPathNameByHandleW(root.native_handle().h, base.data(), DWORD(base.size()), 0);
            if (!n || n >= base.size())
                throw failure{SSH_FX_FAILURE};
            base.resize(n);
            auto target = std::filesystem::path(std::move(base)) / path.make_preferred();
            if (!(dir ? RemoveDirectoryW(target.c_str()) : DeleteFileW(target.c_str())))
                throw std::system_error(GetLastError(), std::system_category());
#else
            if (unlinkat(root.native_handle().fd, path.c_str(), dir ? AT_REMOVEDIR : 0))
                throw std::system_error(errno, std::generic_category());
#endif
            return status(id);
        }
        if (op == SSH_FXP_OPEN)
            return open(in, id, false, root);
        if (op == SSH_FXP_OPENDIR) {
            auto path = relative_path(in.string());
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
            if (ext == open_stat)
                return open(in, id, true, root);
            if (ext == open_at) {
                auto dir = directories.find(std::string(in.string()));
                if (dir == directories.end())
                    throw failure{SSH_FX_FAILURE};
                return open(in, id, true, dir->second.handle);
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
            if (!(access & SSH_FXF_WRITE))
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
                if (in.number() != SSH_FILEXFER_ATTR_SIZE)
                    throw failure{SSH_FX_OP_UNSUPPORTED};
                auto size = in.number<uint64_t>();
                in.finish();
                f.truncate(size).value();
            } else {
                in.finish();
                f.barrier(file::barrier_kind::wait_all).value();
            }
        }
        return status(id);
    }

    int run() {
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
                for (auto ext : {open_stat, open_at, fsync_ext}) {
                    version.string(ext);
                    version.string("1");
                }
                version.send();
                ready = true;
                continue;
            }
            try {
                serve(in, op, id).send();
            } catch (failure e) {
                status(id, e.code).send();
            } catch (const std::system_error &e) {
                auto code = e.code();
                status(id, code == std::errc::no_such_file_or_directory ? SSH_FX_NO_SUCH_FILE :
                           code == std::errc::permission_denied ? SSH_FX_PERMISSION_DENIED : SSH_FX_FAILURE).send();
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
    if ((argc != 2 && argc != 3) || (argc == 3 && std::filesystem::path(argv[2]) != "--read-only")) {
        std::cerr << "Usage: ssho-fs-server TRUSTED_ROOT [--read-only]\n";
        return 2;
    }
#ifdef _WIN32
    _setmode(_fileno(stdin), _O_BINARY);
    _setmode(_fileno(stdout), _O_BINARY);
#else
    umask(0077);
#endif
    std::ios::sync_with_stdio(false);
    std::cin.tie(nullptr);
    std::cout.exceptions(std::ios::badbit | std::ios::failbit);
    return session{io::path_handle::path(argv[1]).value(), argc == 3}.run();
} catch (const std::exception &e) {
    std::cerr << e.what() << '\n';
    return 1;
}
