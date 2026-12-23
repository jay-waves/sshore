#pragma once

#include "types.hpp"
#include <filesystem>
#include <format>
#include <cstdio>
#include <memory>
#include <system_error>
#include <fcntl.h>
#include <sys/file.h>
#include <sys/stat.h>
#include <unistd.h>

namespace ssho {
class pool_backend {
  protected:
    enum class lane : u32 { address, tcp, udp };
    using path = std::filesystem::path;
    using lease = box<FILE, decltype([](FILE *f) { fclose(f); })>;
    static path state_dir() {
        auto dir = "/tmp/ssho-tunnel-" + std::to_string(geteuid());
        struct stat st{};
        if ((mkdir(dir.c_str(), 0700) && errno != EEXIST) || lstat(dir.c_str(), &st) ||
            !S_ISDIR(st.st_mode) || st.st_uid != geteuid() || (st.st_mode & 077))
            throw std::runtime_error("Unsafe tunnel state directory");
        return dir;
    }
    static lease serialize(const path &dir) {
        lease h(fopen((dir / "guard").c_str(), "ae"));
        if (!h || flock(fileno(h.get()), LOCK_EX))
            throw std::system_error(errno, std::generic_category());
        return h;
    }
    static lease claim(const path &dir, u32 slot, lane part, bool existing = false) {
        lease h(fopen((dir / "leases").c_str(), "a+e"));
        if (!h)
            throw std::system_error(errno, std::generic_category());
        // One byte per address and transport. OFD locks disappear on close,
        // independently of any other leases held by this process.
        struct flock lock{};
        lock.l_start = 3 * slot + u32(part);
        lock.l_len = 1;
        lock.l_type = F_WRLCK;
        const int fd = fileno(h.get());
        if (fcntl(fd, F_OFD_GETLK, &lock) < 0)
            throw std::system_error(errno, std::generic_category());
        if (existing != (lock.l_type != F_UNLCK))
            return {};
        lock.l_type = part == lane::address ? F_RDLCK : F_WRLCK;
        lock.l_pid = 0;
        if (fcntl(fd, F_OFD_SETLK, &lock) < 0)
            throw std::system_error(errno, std::generic_category());
        return h;
    }
};
} // namespace ssho
