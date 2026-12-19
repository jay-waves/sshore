#pragma once

#include "types.hpp"
#include <filesystem>
#include <format>
#include <cstdio>
#include <fstream>
#include <memory>
#include <system_error>
#ifdef _WIN32
#include <windows.h>
#include <shlobj.h>
#else
#include <fcntl.h>
#include <sys/file.h>
#include <sys/stat.h>
#include <unistd.h>
#endif

namespace ssho {
// Capture workers are separate processes. Kernel objects own the leases so a
// crash cannot leave an address busy. The registry only records lookup hints.
class tunnel_pool {
    enum class lane : u32 { address, tcp, udp };
    using path = std::filesystem::path;
#ifdef _WIN32
    using lease = box<void, decltype([](HANDLE h) { CloseHandle(h); })>;
    static path state_dir() {
        wchar_t *raw = nullptr;
        if (FAILED(SHGetKnownFolderPath(FOLDERID_LocalAppData, 0, nullptr, &raw)))
            throw std::runtime_error("Cannot locate account tunnel state");
        box<wchar_t, decltype(&CoTaskMemFree)> owner(raw, CoTaskMemFree);
        return path(raw) / L"ssho" / L"tunnel";
    }
    static lease claim(const path &, u32 slot, lane part, bool existing = false) {
        auto name = std::format("Global\\ssho-tunnel-{}-{}", slot, u32(part));
        lease h(CreateEventA(nullptr, TRUE, FALSE, name.c_str()));
        auto err = GetLastError();
        if (!h && err != ERROR_ACCESS_DENIED)
            throw std::system_error(err, std::system_category());
        if (!h || existing != (err == ERROR_ALREADY_EXISTS))
            return {};
        return h;
    }
    static lease serialize(const path &dir) {
        lease h(CreateFileW((dir / "guard").c_str(), GENERIC_READ | GENERIC_WRITE,
                            FILE_SHARE_READ | FILE_SHARE_WRITE, nullptr, OPEN_ALWAYS, 0, nullptr));
        if (h.get() == INVALID_HANDLE_VALUE) {
            auto err = GetLastError();
            h.release();
            throw std::system_error(err, std::system_category());
        }
        OVERLAPPED offset{};
        if (!LockFileEx(h.get(), LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &offset))
            throw std::system_error(GetLastError(), std::system_category());
        return h;
    }
#else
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
#endif
    struct leases {
        lease address, tcp, udp;
    } held;

public:
    u32 acquire(const str &resource, u8 mask, u32 pinned = 0,
                const path &dir = state_dir()) {
        std::filesystem::create_directories(dir);
        auto guard = serialize(dir);
        // Roll back partial claims before releasing the registry lock on any failure.
        leases pending_leases;
        auto &[address, tcp, udp] = pending_leases;
        const auto registry = dir / "routes";
        u32 cursor = 0, slot = 0;
        hash_map<u32, str> routes;
        if (std::filesystem::exists(registry)) {
            std::ifstream in(registry);
            if (!(in >> cursor))
                throw std::runtime_error("Cannot read tunnel address cursor");
            u32 id;
            str key;
            while (in >> id >> key) {
                auto live = claim(dir, id, lane::address, true);
                if (!live)
                    continue;
                routes.emplace(id, key);
                if (key == resource) {
                    slot = id;
                    address = std::move(live);
                }
            }
        }
        if (address && pinned && pinned != slot)
            throw std::runtime_error("Tunnel address changed during reconnect");
        if (!address) {
            constexpr u32 capacity = 65534;
            for (u32 i = 0; i < (pinned ? 1u : capacity); ++i) {
                slot = pinned ? pinned : cursor % capacity + 1;
                if (!pinned)
                    cursor = slot;
                if (routes.contains(slot))
                    continue;
                address = claim(dir, slot, lane::address);
                if (address)
                    break;
            }
            if (!address)
                throw std::runtime_error("No free tunnel address");
            routes.emplace(slot, resource);
        }
        if (((mask & 1) && !(tcp = claim(dir, slot, lane::tcp))) ||
            ((mask & 2) && !(udp = claim(dir, slot, lane::udp))))
            throw std::runtime_error("Tunnel protocol already active at this address");

        const auto pending = dir / "routes.new";
        std::ofstream out(pending);
        out.exceptions(std::ios::failbit | std::ios::badbit);
        out << cursor << '\n';
        for (const auto &[id, key] : routes)
            out << id << ' ' << key << '\n';
        out.close();
        std::filesystem::rename(pending, registry);
        held = std::move(pending_leases);
        return slot;
    }
};
} // namespace ssho
