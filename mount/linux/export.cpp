#include "export_fs.hpp"
#include <format>
#include <algorithm>
#include <tuple>
#include "export_digest.hpp"
#include "export_watch.hpp"
#include "mount_protocol.hpp"
#include <ios>
#include <boost/capy/ex/async_waker.hpp>
#include <boost/corosio/delay.hpp>
#include <boost/corosio/posix_stream_descriptor.hpp>
#include <sys/inotify.h>
#include <unordered_map>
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
auto version(const fio::file &f) {
    struct statx st{};
    if (statx(f.get(), "", AT_EMPTY_PATH, STATX_SIZE | STATX_INO | STATX_MTIME | STATX_CTIME, &st))
        throw std::system_error(errno, std::generic_category());
    return std::tuple{st.stx_size, st.stx_ino, st.stx_mtime.tv_sec, st.stx_mtime.tv_nsec,
                      st.stx_ctime.tv_sec, st.stx_ctime.tv_nsec};
}
} // namespace

bool match_sha256(const fio::path_handle &root, const path &name, str_view expected) {
    return match_digest(root, name, expected, version);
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

    state(const fio::dir &directory, bool filter) : filter_root(filter) {
        int fd = fcntl(directory.get(), F_DUPFD_CLOEXEC, 0);
        if (fd < 0)
            throw std::system_error(errno, std::generic_category());
        stream.reset(fdopendir(fd));
        if (!stream) {
            close(fd);
            throw std::system_error(errno, std::generic_category());
        }
    }
};

directory_cursor::directory_cursor(const fio::dir &directory, bool filter_root)
    : impl(std::make_unique<state>(directory, filter_root)) {}
directory_cursor::~directory_cursor() = default;
directory_cursor::directory_cursor(directory_cursor &&) noexcept = default;
directory_cursor &directory_cursor::operator=(directory_cursor &&) noexcept = default;

opt<directory_entry> directory_cursor::next() {
    for (;;) {
        errno = 0;
        auto *item = readdir(impl->stream.get());
        if (!item) {
            if (errno)
                throw std::system_error(errno, std::generic_category());
            return {};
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
        return directory_entry{name, {u64(st.st_size), u32(st.st_mode),
            u32(st.st_atim.tv_sec), u32(st.st_mtim.tv_sec),
            fio::object_id(st.st_mode, st.st_dev, st.st_ino,
                           u64(st.st_mtim.tv_sec) * 1000000000 + st.st_mtim.tv_nsec)}};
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
    return fs::canonical(home);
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

selected_root select_root(str_view request, const export_fs::path &home) {
    auto path = requested_root(request, home);
    auto root = fio::dir::open(path);
    auto name = wire_path(root.current_path());
    return {std::move(root), "unix", std::move(name)};
}

arr<u64, 11> volume_info(const fio::fd &file, bool read_only) {
    struct statvfs st{};
    if (fstatvfs(file.get(), &st))
        throw std::system_error(errno, std::generic_category());
    return {st.f_bsize, st.f_frsize, st.f_blocks, st.f_bfree, st.f_bavail,
            st.f_files, st.f_ffree, st.f_favail, st.f_fsid,
            u64((read_only || (st.f_flag & ST_RDONLY) ? 1 : 0) | (st.f_flag & ST_NOSUID ? 2 : 0)),
            st.f_namemax};
}
opt<str> read_link(const fio::path_handle &root, const export_fs::path &path) {
    str target(4096, 0);
    auto dir = export_fs::parent(root, path);
    auto size = readlinkat(dir.get(), path.filename().c_str(), target.data(), target.size());
    if (size < 0)
        throw std::system_error(errno, std::generic_category());
    if (usize(size) == target.size())
        throw std::system_error(errors::filename_too_long);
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
// inotify instances are limited per user. Share one epoll descriptor across
// all tags, including multiple names for the same watched directory.
struct inotify_source;
struct subscription final : directory_watch {
    inotify_source &source;
    int wd;
    capy::async_waker ready;
    bool reset{};

    subscription(inotify_source &, const fio::dir &);
    ~subscription() override;
    task<bool> next() override;
};

struct inotify_source {
    csio::posix_stream_descriptor input;
    std::unordered_multimap<int, subscription *> watches;
    bool failed{};

    explicit inotify_source(csio::io_context &ctx) : input(ctx) {
        unique_fd handle(inotify_init1(IN_NONBLOCK | IN_CLOEXEC));
        if (handle.value < 0) throw std::system_error(errno, std::generic_category());
        if (auto ec = input.assign(handle.value)) throw std::system_error(ec);
        handle.release();
    }

    void collect() {
        alignas(inotify_event) arr<char, 32768> buf;
        for (int pass = 0; pass < 16; ++pass) {
            const auto size = read(input.native_handle(), buf.data(), buf.size());
            if (size < 0) {
                if (errno == EINTR) continue;
                if (errno == EAGAIN) return;
                throw std::system_error(errno, std::generic_category());
            }
            for (isize pos = 0; pos < size;) {
                const auto &event = *reinterpret_cast<const inotify_event *>(buf.data() + pos);
                pos += sizeof(event) + event.len;
                if (event.mask & IN_Q_OVERFLOW) {
                    for (auto &[wd, watch] : watches) {
                        watch->reset = true;
                        watch->ready.wake();
                    }
                    continue;
                }
                auto [it, end] = watches.equal_range(event.wd);
                for (; it != end; ++it) {
                    auto &watch = *it->second;
                    if (event.mask & (IN_DELETE | IN_MOVED_FROM | IN_MOVE_SELF | IN_DELETE_SELF | IN_IGNORED))
                        watch.reset = true;
                    watch.ready.wake();
                }
            }
        }
    }

    task<void> run() {
        using namespace std::chrono_literals;
        for (;;) {
            auto [ec] = co_await input.wait(csio::wait_type::read);
            if (ec) throw std::system_error(ec);
            auto [timer_error] = co_await csio::delay(2ms);
            if (timer_error) throw std::system_error(timer_error);
            collect();
        }
    }
};

subscription::subscription(inotify_source &owner, const fio::dir &dir) : source(owner) {
    if (source.failed) throw std::system_error(errors::io_error);
    auto pinned = std::format("/proc/self/fd/{}", dir.get());
    constexpr u32 mask = IN_CREATE | IN_DELETE | IN_MODIFY | IN_ATTRIB | IN_MOVE |
                         IN_MOVE_SELF | IN_DELETE_SELF | IN_ONLYDIR;
    wd = inotify_add_watch(source.input.native_handle(), pinned.c_str(), mask);
    if (wd < 0) throw std::system_error(errno, std::generic_category());
    source.watches.emplace(wd, this);
}

subscription::~subscription() {
    auto [first, last] = source.watches.equal_range(wd);
    source.watches.erase(std::find_if(first, last, [this](auto &item) { return item.second == this; }));
    if (!source.watches.contains(wd)) inotify_rm_watch(source.input.native_handle(), wd);
}

task<bool> subscription::next() {
    auto [ec] = co_await ready.wait();
    if (ec) throw std::system_error(ec);
    if (source.failed) throw std::system_error(errors::io_error);
    co_return std::exchange(reset, false);
}
} // namespace

watch_factory monitor(csio::io_context &ctx, std::stop_token stop) {
    auto source = std::make_shared<inotify_source>(ctx);
    capy::run_async(ctx.get_executor(), stop, [source](std::exception_ptr = {}) noexcept {
        source->failed = true;
        for (auto &[wd, watch] : source->watches) watch->ready.wake();
    })(source->run());
    return [source](fio::dir dir) { return std::make_unique<subscription>(*source, dir); };
}
} // namespace ssho::export_fs
