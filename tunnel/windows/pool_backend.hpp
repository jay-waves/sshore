#pragma once

#include "types.hpp"
#include <filesystem>
#include <format>
#include <cstdio>
#include <memory>
#include <system_error>
#include <windows.h>
#include <shlobj.h>

namespace ssho {
class pool_backend {
  protected:
    enum class lane : u32 { address, tcp, udp };
    using path = std::filesystem::path;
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
};
} // namespace ssho
