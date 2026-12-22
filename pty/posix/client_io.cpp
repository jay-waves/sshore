#include "client_io.hpp"
#include <cerrno>
#include <poll.h>
#include <unistd.h>

using namespace ssho;

namespace pty {
error_code write_stdout(std::string_view data) {
    while (!data.empty()) {
        auto n = ::write(STDOUT_FILENO, data.data(), data.size());
        if (n < 0 && errno == EINTR) continue;
        if (n <= 0) return {errno ? errno : EIO, std::generic_category()};
        data.remove_prefix(static_cast<size_t>(n));
    }
    return {};
}

error_code read_stdin(char *data, size_t cap, size_t &count, bool &eof) {
    pollfd pfd{STDIN_FILENO, POLLIN | POLLHUP, 0};
    int ready;
    do ready = ::poll(&pfd, 1, 0); while (ready < 0 && errno == EINTR);
    if (ready < 0) return {errno, std::generic_category()};
    if (!ready) { count = 0; eof = false; return {}; }
    auto n = ::read(STDIN_FILENO, data, cap);
    if (n < 0 && errno == EINTR) { count = 0; eof = false; return {}; }
    if (n < 0) return {errno, std::generic_category()};
    count = static_cast<size_t>(n); eof = n == 0;
    return {};
}
} // namespace pty
