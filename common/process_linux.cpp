#include "process.hpp"
#include "procfs_linux.hpp"

#include <llfio/llfio.hpp>

#include <cerrno>
#include <limits.h>
#include <sstream>
#include <sys/stat.h>
#include <unistd.h>

using namespace ssho;
namespace io = LLFIO_V2_NAMESPACE;

namespace {
str read_record(const io::path_handle &directory, str_view name) {
    auto file = io::file_handle::file(directory, str(name)).value();
    str record;
    io::byte buffer[4096];
    while (auto count = file.read(record.size(), {{buffer, sizeof(buffer)}}).value())
        record.append(reinterpret_cast<const char *>(buffer), count);
    return record;
}
}

result<str> ssho::procfs::read_self(str_view name) try {
    return read_record({}, "/proc/self/" + str(name));
} catch (const std::system_error &e) {
    return std::unexpected(e.code());
}

namespace ssho::process {
namespace {
error_code last_error() { return {errno, std::generic_category()}; }

result<str> start_time(const str &record) {
    // Field 2 (comm) can contain whitespace, newlines and parentheses.
    const auto end = record.rfind(')');
    const auto invalid = std::make_error_code(std::errc::invalid_argument);
    if (end == str::npos || record.find('(') >= end) return std::unexpected(invalid);

    std::istringstream fields(record.substr(end + 1));
    str field;
    if (!(fields >> field)) return std::unexpected(invalid);
    if (field == "Z" || field == "X")
        return std::unexpected(std::make_error_code(std::errc::no_such_process));
    // State was field 3. Keep starttime (field 22) in decimal clock ticks.
    for (int index = 4; index <= 22; ++index)
        if (!(fields >> field)) return std::unexpected(invalid);
    return field;
}
} // namespace

namespace {
result<io::directory_handle> owned_directory(u32 pid) {
    auto directory = io::directory_handle::directory({}, "/proc/" + std::to_string(pid)).value();
    struct stat owner{};
    if (::fstat(directory.native_handle().fd, &owner) < 0) return std::unexpected(last_error());
    if (owner.st_uid != ::geteuid())
        return std::unexpected(std::make_error_code(std::errc::permission_denied));
    return directory;
}
}

result<str> live_identity(u32 pid) try {
    auto directory = owned_directory(pid);
    if (!directory) return std::unexpected(directory.error());
    return start_time(read_record(*directory, "stat"));
} catch (const std::system_error &e) {
    return std::unexpected(e.code());
}

result<str> working_directory(u32 pid) try {
    auto directory = owned_directory(pid);
    if (!directory) return std::unexpected(directory.error());
    auto identity = start_time(read_record(*directory, "stat"));
    if (!identity) return std::unexpected(identity.error());
    char path[PATH_MAX];
    auto n = ::readlinkat(directory->native_handle().fd, "cwd", path, sizeof(path));
    if (n < 0) return std::unexpected(last_error());
    if (n == sizeof(path)) return std::unexpected(std::make_error_code(std::errc::filename_too_long));
    return str(path, static_cast<usize>(n));
} catch (const std::system_error &e) {
    return std::unexpected(e.code());
}

result<str> process_name(u32 pid) try {
    auto name = read_record({}, "/proc/" + std::to_string(pid) + "/comm");
    if (name.ends_with('\n')) name.pop_back();
    return name;
} catch (const std::system_error &e) {
    return std::unexpected(e.code());
}

} // namespace ssho::process
