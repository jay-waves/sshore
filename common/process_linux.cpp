#include "process.hpp"
#include "try.hpp"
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
template<class T>
result<T> from_llfio(io::result<T> value) {
    if (!value) return std::unexpected(make_error_code(value.error()));
    return std::move(value).value();
}

result<str> read_record(const io::path_handle &directory, str_view name) {
    TRY_VALUE(file, from_llfio(io::file_handle::file(directory, str(name))));
    str record;
    io::byte buffer[4096];
    for (;;) {
        TRY_VALUE(count, from_llfio(file.read(record.size(), {{buffer, sizeof(buffer)}})));
        if (!count) break;
        record.append(reinterpret_cast<const char *>(buffer), count);
    }
    return record;
}
}

result<str> ssho::procfs::read_self(str_view name) {
    return read_record({}, "/proc/self/" + str(name));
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
    TRY_VALUE(directory, from_llfio(io::directory_handle::directory({}, "/proc/" + std::to_string(pid))));
    struct stat owner{};
    if (::fstat(directory.native_handle().fd, &owner) < 0) return std::unexpected(last_error());
    if (owner.st_uid != ::geteuid())
        return std::unexpected(std::make_error_code(std::errc::permission_denied));
    return directory;
}
}

result<str> live_identity(u32 pid) {
    TRY_VALUE(directory, owned_directory(pid));
    TRY_VALUE(record, read_record(directory, "stat"));
    return start_time(record);
}

result<str> working_directory(u32 pid) {
    TRY_VALUE(directory, owned_directory(pid));
    TRY_VALUE(record, read_record(directory, "stat"));
    TRY(start_time(record));
    char path[PATH_MAX];
    auto n = ::readlinkat(directory.native_handle().fd, "cwd", path, sizeof(path));
    if (n < 0) return std::unexpected(last_error());
    if (n == sizeof(path)) return std::unexpected(std::make_error_code(std::errc::filename_too_long));
    return str(path, static_cast<usize>(n));
}

result<str> process_name(u32 pid) {
    TRY_VALUE(name, read_record({}, "/proc/" + std::to_string(pid) + "/comm"));
    if (name.ends_with('\n')) name.pop_back();
    return name;
}

} // namespace ssho::process
