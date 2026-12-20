#pragma once

#include "../../common/types.hpp"

namespace pty {

struct size {
    ssho::u16 columns{80};
    ssho::u16 rows{24};

    static constexpr bool valid(unsigned cols, unsigned lines) {
        return cols && lines && cols <= 32767 && lines <= 32767;
    }
    constexpr bool valid() const { return valid(columns, rows); }
};

struct spawn_options {
    ssho::str command;
    ssho::str term{"xterm-256color"};
    size initial_size{};
    ssho::str delegated_cgroup;
    ssho::str directory;
    ssho::opt<ssho::vec<ssho::str>> environment;
};

struct read_result {
    ssho::usize bytes{};
    bool eof{};
};

struct wait_result {
    bool exited{};
    ssho::opt<int> status;
    ssho::str signal{};
};

// One session owns one PTY and one process tree. Implementations serialize
// operations on native handles and make close idempotent.
class session {
public:
    virtual ~session() = default;
    virtual ssho::str foreground_name() { return {}; }
    virtual ssho::result<read_result> read(std::span<std::byte> output) = 0;
    virtual ssho::result<ssho::usize> write(ssho::bytes_view input) = 0;
    // End input while preserving the output side until the child exits.
    virtual ssho::result<void> close_write() = 0;
    virtual ssho::result<void> resize(size value) = 0;
    virtual ssho::result<void> signal(ssho::str_view name) = 0;
    virtual ssho::result<wait_result> wait() = 0;
    virtual ssho::result<void> close() = 0;
};

ssho::result<ssho::box<session>> start_local(const spawn_options &options);

#ifdef _WIN32
// Run a distro worker on the caller's raw stdio, without a Windows PTY.
ssho::result<int> run_wsl_worker(ssho::str_view distro, ssho::str_view command);
#endif

} // namespace pty
