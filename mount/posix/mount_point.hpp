#pragma once

#include <cerrno>
#include <cstdlib>
#include <filesystem>
#include <stdexcept>
#include <string_view>
#include <sys/stat.h>
#include <unistd.h>
#include <vector>

namespace ssho {
namespace fs = std::filesystem;
class mount_directory {
    using path = fs::path;
    std::vector<path> created;

    static struct stat inspect(const path &dir) {
        struct stat info{};
        if (::lstat(dir.c_str(), &info) || !S_ISDIR(info.st_mode) ||
            info.st_uid != ::geteuid() || (info.st_mode & 0022))
            throw std::runtime_error("Unsafe mount directory: " + dir.string());
        return info;
    }

public:
    mount_directory() = default;
    mount_directory(const mount_directory &) = delete;
    mount_directory &operator=(const mount_directory &) = delete;

    ~mount_directory() {
        // Never unlink a replacement file or remove a pre-existing directory.
        for (auto it = created.rbegin(); it != created.rend(); ++it)
            if (::rmdir(it->c_str()))
                break;
    }

    path prepare(std::string_view hostname, std::string_view root, bool windows) {
        const char *home = std::getenv("HOME");
        if (!home || *home != '/' || std::string_view(home).find_first_of("\r\n") != std::string_view::npos)
            throw std::runtime_error("Expected an absolute home directory");
        path point = path(home) / "n";
        if (::mkdir(point.c_str(), 0700) && errno != EEXIST)
            throw std::system_error(errno, std::generic_category(), "Cannot create ~/n");
        const auto device = inspect(point).st_dev;
        auto append = [&](std::string_view name) {
            if (name.empty() || name == "." || name == ".." || name.find_first_of("/\\:\r\n") != name.npos)
                throw std::invalid_argument("Invalid mount path component");
            point /= name;
            if (::mkdir(point.c_str(), 0700) == 0)
                created.push_back(point);
            else if (errno != EEXIST)
                throw std::system_error(errno, std::generic_category(), point.string());
            if (inspect(point).st_dev != device)
                throw std::runtime_error("Path crosses another mount: " + point.string());
        };
        append(hostname);
        if (!root.starts_with('/'))
            throw std::invalid_argument("Expected an absolute remote root");
        root.remove_prefix(1);
        if (windows && root.size() >= 2 && root[1] == ':' && (root.size() == 2 || root[2] == '/')) {
            const char drive = root.front() | 32;
            if (drive < 'a' || drive > 'z')
                throw std::invalid_argument("Invalid drive");
            append({&drive, 1});
            root.remove_prefix(root.size() == 2 ? 2 : 3);
        }
        while (!root.empty()) {
            auto end = root.find('/');
            append(root.substr(0, end));
            if (end == root.npos)
                break;
            root.remove_prefix(end + 1);
        }
        if (!fs::is_empty(point))
            throw std::runtime_error("Mount directory is occupied: " + point.string());
        return point;
    }
};
} // namespace ssho
