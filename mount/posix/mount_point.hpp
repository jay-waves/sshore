#pragma once

#include <format>
#include <cerrno>
#include <cstdlib>
#include <filesystem>
#include <stdexcept>
#include <string_view>
#include <sys/stat.h>
#include <unistd.h>

namespace ssho {
namespace fs = std::filesystem;
class mount_directory {
    using path = fs::path;
    path created;

    static struct stat inspect(const path &dir) {
        struct stat info{};
        if (::lstat(dir.c_str(), &info) || !S_ISDIR(info.st_mode) ||
            info.st_uid != ::geteuid() || (info.st_mode & 0022))
            throw std::runtime_error(std::format("Unsafe mount directory: {}", dir.string()));
        return info;
    }

public:
    mount_directory() = default;
    mount_directory(const mount_directory &) = delete;
    mount_directory &operator=(const mount_directory &) = delete;

    ~mount_directory() {
        // Never unlink a replacement file or remove a pre-existing directory.
        if (!created.empty()) ::rmdir(created.c_str());
    }

    path prepare(std::string_view hostname) {
        const char *home = std::getenv("HOME");
        if (!home || *home != '/' || std::string_view(home).find_first_of("\r\n") != std::string_view::npos)
            throw std::runtime_error("Expected an absolute home directory");
        path point = path(home) / "n";
        if (::mkdir(point.c_str(), 0700) && errno != EEXIST)
            throw std::system_error(errno, std::generic_category(), "Cannot create ~/n");
        const auto device = inspect(point).st_dev;
        if (hostname.empty() || hostname == "." || hostname == ".." || hostname.find_first_of("/\\:\r\n") != hostname.npos)
            throw std::invalid_argument("Invalid mount path component");
        point /= hostname;
        if (::mkdir(point.c_str(), 0700) == 0)
            created = point;
        else if (errno != EEXIST)
            throw std::system_error(errno, std::generic_category(), point.string());
        if (inspect(point).st_dev != device)
            throw std::runtime_error(std::format("Path crosses another mount: {}", point.string()));
        if (!fs::is_empty(point))
            throw std::runtime_error(std::format("Mount directory is occupied: {}", point.string()));
        return point;
    }
};
} // namespace ssho
