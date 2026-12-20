#include "process.hpp"
#include "unique_fd.hpp"

#include <cerrno>
#include <fcntl.h>
#include <sstream>
#include <sys/stat.h>
#include <unistd.h>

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

result<str> live_identity(u32 pid) {
    // Resolve stat relative to the same process directory even if the PID is reused.
    const auto path = "/proc/" + std::to_string(pid);
    unique_fd directory(::open(path.c_str(), O_DIRECTORY | O_RDONLY | O_CLOEXEC));
    if (directory.value < 0) return std::unexpected(last_error());
    struct stat owner{};
    if (::fstat(directory.value, &owner) < 0) return std::unexpected(last_error());
    if (owner.st_uid != ::geteuid())
        return std::unexpected(std::make_error_code(std::errc::permission_denied));

    unique_fd file(::openat(directory.value, "stat", O_RDONLY | O_CLOEXEC));
    if (file.value < 0) return std::unexpected(last_error());
    str record;
    char buffer[1024];
    for (;;) {
        const auto count = ::read(file.value, buffer, sizeof(buffer));
        if (count < 0 && errno == EINTR) continue;
        if (count < 0) return std::unexpected(last_error());
        if (count == 0) return start_time(record);
        record.append(buffer, static_cast<usize>(count));
    }
}

} // namespace ssho::process
