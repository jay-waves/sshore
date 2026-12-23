#include "export_fs.hpp"
#include "export_host.hpp"
#include <libssh/sftp.h>
#include <algorithm>
#include <tuple>
#include <openssl/evp.h>
#include "export_watch.hpp"
#include "mount_protocol.hpp"
#include <ios>
#include <condition_variable>
#include <mutex>
#include <thread>
#include <sys/inotify.h>
#include "export_platform.hpp"
#include <dirent.h>
#include <fcntl.h>
#include <sys/stat.h>
#include <sys/statvfs.h>
#include <unistd.h>
#include <cstdlib>
#include <stdexcept>

namespace ssho::export_fs {
namespace {
class sha256 {
    box<EVP_MD_CTX, decltype(&EVP_MD_CTX_free)> ctx{EVP_MD_CTX_new(), EVP_MD_CTX_free};
public:
    sha256() {
    }
    sha256(const sha256 &) = delete;
    sha256 &operator=(const sha256 &) = delete;
    ~sha256() {
    }

    void start() {
        if (!ctx || EVP_DigestInit_ex(ctx.get(), EVP_sha256(), nullptr) != 1)
            throw std::system_error(std::make_error_code(std::errc::io_error), "Cannot initialize SHA-256");
    }

    void update(const u8 *data, usize size) {
        if (EVP_DigestUpdate(ctx.get(), data, size) != 1)
            throw std::system_error(std::make_error_code(std::errc::io_error), "Cannot update SHA-256");
    }

    arr<u8, 32> finish() {
        arr<u8, 32> digest{};
        if (EVP_DigestFinal_ex(ctx.get(), digest.data(), nullptr) != 1)
            throw std::system_error(std::make_error_code(std::errc::io_error), "Cannot finish SHA-256");
        return digest;
    }
};

auto version(const file &f) {
    using want = io::stat_t::want;
    io::stat_t st(f, want::ino | want::size | want::mtim | want::ctim);
    return std::tuple{st.st_size, st.st_ino, st.st_mtim, st.st_ctim};
}
} // namespace

bool match_sha256(const base &root, const path &name, str_view expected) {
    auto f = open_file(root, name, access::read);
    auto before = version(f);
    const auto size = std::get<0>(before);
    sha256 hash;
    hash.start();
    vec<u8> block(128 * 1024);
    for (u64 offset = 0; offset < size;) {
        const auto length = std::min<u64>(block.size(), size - offset);
        auto n = f.read(offset, {{reinterpret_cast<io::byte *>(block.data()), length}}).value();
        if (!n)
            return false;
        hash.update(block.data(), n);
        offset += n;
    }
    const auto digest = hash.finish();
    if (str_view(reinterpret_cast<const char *>(digest.data()), digest.size()) != expected)
        return false;
    // A replacement can leave the original handle unchanged.
    return before == version(f) && before == version(open_file(root, name, access::inspect));
}
} // namespace ssho::export_fs

namespace ssho::export_server {
namespace {
bool hidden_root_name(str_view name) { return name == "n" || name == ".ssho"; }
}

struct directory_cursor::state {
    struct closer { void operator()(DIR *dir) const { closedir(dir); } };
    box<DIR, closer> stream;
    bool filter_root;

    state(const export_fs::directory &directory, bool filter) : filter_root(filter) {
        int fd = fcntl(directory.native_handle().fd, F_DUPFD_CLOEXEC, 0);
        if (fd < 0)
            throw std::system_error(errno, std::generic_category());
        stream.reset(fdopendir(fd));
        if (!stream) {
            close(fd);
            throw std::system_error(errno, std::generic_category());
        }
    }
};

directory_cursor::directory_cursor(const export_fs::directory &directory, bool filter_root)
    : impl(std::make_unique<state>(directory, filter_root)) {}
directory_cursor::~directory_cursor() = default;
directory_cursor::directory_cursor(directory_cursor &&) noexcept = default;
directory_cursor &directory_cursor::operator=(directory_cursor &&) noexcept = default;

vec<directory_entry> directory_cursor::next(usize max_bytes, bool &eof) {
    vec<directory_entry> entries;
    usize bytes{};
    eof = false;
    while (bytes < max_bytes) {
        errno = 0;
        auto *item = readdir(impl->stream.get());
        if (!item) {
            if (errno)
                throw std::system_error(errno, std::generic_category());
            eof = true;
            break;
        }
        str_view name(item->d_name);
        if (name == "." || name == ".." || (impl->filter_root && hidden_root_name(name)))
            continue;
        struct stat st{};
        if (fstatat(dirfd(impl->stream.get()), item->d_name, &st, AT_SYMLINK_NOFOLLOW)) {
            if (errno == ENOENT)
                continue;
            throw std::system_error(errno, std::generic_category());
        }
        if (!S_ISREG(st.st_mode) && !S_ISDIR(st.st_mode) && !S_ISLNK(st.st_mode))
            continue;
        entries.push_back({str(name), u64(st.st_size), u32(st.st_mode),
                           u32(st.st_atim.tv_sec), u32(st.st_mtim.tv_sec)});
        bytes += name.size() + 32;
    }
    return entries;
}

u32 file_mode(const export_fs::io::handle &, const export_fs::io::stat_t &st) {
    using enum std::filesystem::file_type;
    return (st.st_type == directory ? S_IFDIR : st.st_type == symlink ? S_IFLNK : S_IFREG)
           | (st.st_perms & 0777);
}

void apply_attributes(export_fs::file &file, bool, u32 flags, u32 options,
                      u32 mode, u32 atime, u32 mtime, u64 size) {
    const auto fd = file.native_handle().fd;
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

bool management_name(const export_fs::path &name) { return hidden_root_name(name.native()); }
bool management_alias(const export_fs::path &) { return false; }

str wire_path(const export_fs::path &path) {
    auto bytes = path.u8string();
    return {reinterpret_cast<const char *>(bytes.data()), bytes.size()};
}

} // namespace ssho::export_server

namespace ssho::export_host {
str host_name() {
    char name[256]{};
    if (gethostname(name, sizeof name - 1))
        throw std::runtime_error("Cannot identify export host");
    return name;
}

export_fs::path login_home() {
    auto home = std::getenv("HOME");
    if (!home || !export_fs::path(home).is_absolute())
        throw std::runtime_error("Missing login home");
    return std::filesystem::canonical(home);
}
void configure_stdio() { umask(0077); }
} // namespace ssho::export_host

namespace ssho::export_server {
export_fs::path requested_root(str_view name, const export_fs::path &home) {
    if (name == "~")
        return home;
    if (name.starts_with("~/")) {
        name.remove_prefix(2);
        while (name.starts_with('/'))
            name.remove_prefix(1);
        export_fs::path child(std::u8string_view(reinterpret_cast<const char8_t *>(name.data()), name.size()));
        if (child.has_root_path())
            throw std::invalid_argument("Invalid home-relative path");
        return home / child;
    }
    export_fs::path path(std::u8string_view(reinterpret_cast<const char8_t *>(name.data()), name.size()));
    if (path.is_absolute())
        return path;
    if (path.has_root_path())
        throw std::invalid_argument("Expected an absolute drive or share");
    return home / path;
}

selected_root select_root(const export_fs::path &path) {
    auto root = export_fs::io::path_handle::path(path).value();
    auto name = wire_path(root.current_path().value());
    return {std::move(root), "unix", std::move(name)};
}

arr<u64, 11> volume_info(const export_fs::io::handle &file, bool read_only) {
    struct statvfs st{};
    if (fstatvfs(file.native_handle().fd, &st))
        throw std::system_error(errno, std::generic_category());
    return {st.f_bsize, st.f_frsize, st.f_blocks, st.f_bfree, st.f_bavail,
            st.f_files, st.f_ffree, st.f_favail, st.f_fsid,
            u64((read_only || (st.f_flag & ST_RDONLY) ? 1 : 0) | (st.f_flag & ST_NOSUID ? 2 : 0)),
            st.f_namemax};
}
opt<str> read_link(const export_fs::io::path_handle &root, const export_fs::path &path) {
    str target(4096, 0);
    auto dir = export_fs::parent(root, path);
    auto size = readlinkat(dir.native_handle().fd, path.filename().c_str(), target.data(), target.size());
    if (size < 0)
        throw std::system_error(errno, std::generic_category());
    if (usize(size) == target.size())
        throw std::system_error(std::make_error_code(std::errc::filename_too_long));
    target.resize(size);
    return target;
}
bool supports_readlink() { return true; }
} // namespace ssho::export_server

int main(int argc, char **argv) {
    ssho::vec<ssho::str> arguments;
    ssho::vec<const char *> pointers;
    arguments.reserve(argc);
    pointers.reserve(argc + 1);
    for (int i = 0; i < argc; ++i) {
        auto bytes = ssho::export_fs::path(argv[i]).u8string();
        arguments.emplace_back(reinterpret_cast<const char *>(bytes.data()), bytes.size());
    }
    for (const auto &argument : arguments)
        pointers.push_back(argument.c_str());
    pointers.push_back(nullptr);
    return ssho::export_host::run(argc, pointers.data());
}



namespace ssho::export_fs {
namespace {
using namespace std::chrono_literals;


struct changes {
    bool reset{};
    vec<str> paths;

    void add(const str &name) {
        if (!reset && std::ranges::find(paths, name) == paths.end())
            paths.push_back(name);
    }
};

struct inotify_source {
    int fd = inotify_init1(IN_NONBLOCK | IN_CLOEXEC);
    inotify_source() {
        if (fd < 0)
            throw std::system_error(errno, std::generic_category());
    }
    inotify_source(const inotify_source &) = delete;
    ~inotify_source() { close(fd); }
};
} // namespace

struct directory_watches::state {
    std::mutex mutex;
    std::condition_variable_any wake;
    inotify_source source;
    hash_map<int, str> watches;
    notify send;
    std::jthread reader;

    explicit state(notify fn) : send(fn), reader([this](std::stop_token stop) { run(stop); }) {}

    void replace(directory dir, str name, str_view remove) {
        std::lock_guard lock(mutex);
        for (auto it = watches.begin(); it != watches.end();) {
            if (it->second == remove || it->second == name) {
                inotify_rm_watch(source.fd, it->first);
                it = watches.erase(it);
            } else {
                ++it;
            }
        }
        if (watches.size() >= watch_limit)
            throw std::system_error(std::make_error_code(std::errc::no_buffer_space));
        // Resolve through the already confined handle, never the untrusted path.
        auto pinned = "/proc/self/fd/" + std::to_string(dir.native_handle().fd);
        constexpr u32 mask = IN_CREATE | IN_DELETE | IN_MODIFY | IN_ATTRIB | IN_MOVE |
                             IN_MOVE_SELF | IN_DELETE_SELF | IN_ONLYDIR;
        int id = inotify_add_watch(source.fd, pinned.c_str(), mask);
        if (id < 0)
            throw std::system_error(errno, std::generic_category());
        watches.insert_or_assign(id, std::move(name));
        wake.notify_one();
    }

    changes collect() {
        changes batch;
        alignas(inotify_event) arr<char, 32768> buf;
        // Bound drain time under sustained churn so subscriptions still make progress.
        for (int pass = 0; pass < 16; ++pass) {
            const auto size = read(source.fd, buf.data(), buf.size());
            if (size < 0) {
                if (errno != EAGAIN && errno != EINTR)
                    batch.reset = true;
                break;
            }
            for (isize pos = 0; pos < size;) {
                const auto &event = *reinterpret_cast<const inotify_event *>(buf.data() + pos);
                pos += sizeof(event) + event.len;
                if (event.mask & IN_Q_OVERFLOW)
                    batch.reset = true;
                auto it = watches.find(event.wd);
                if (it == watches.end())
                    continue;
                if (event.mask & (IN_DELETE | IN_MOVED_FROM | IN_MOVE_SELF | IN_DELETE_SELF | IN_IGNORED))
                    batch.reset = true;
                if (event.mask & IN_IGNORED)
                    watches.erase(it);
                else
                    batch.add(it->second);
            }
        }
        return batch;
    }

    void run(std::stop_token stop) {
        std::unique_lock lock(mutex);
        while (!stop.stop_requested()) {
            if (!wake.wait(lock, stop, [&] { return !watches.empty(); }))
                break;
            wake.wait_for(lock, stop, 50ms, [] { return false; });
            if (stop.stop_requested())
                break;
            auto batch = collect();
            lock.unlock();
            try {
                if (batch.reset)
                    send({});
                else
                    for (const auto &dir : batch.paths)
                        send(dir);
            } catch (const std::ios_base::failure &) {
                return;
            }
            lock.lock();
        }
    }
};

directory_watches::directory_watches(notify fn) : impl(std::make_unique<state>(fn)) {}
directory_watches::~directory_watches() = default;
void directory_watches::replace(directory dir, str name, str_view remove) {
    impl->replace(std::move(dir), std::move(name), remove);
}
} // namespace ssho::export_fs
