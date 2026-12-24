#pragma once

#include "coroutines.hpp"
#include <utility>

namespace pty {

using waits = ssho::vec<ssho::task<ssho::results<>>>;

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
    ssho::vec<ssho::str> arguments; // Separate operands after the shell command.
    ssho::str term{"xterm-256color"};
    size initial_size{};
    ssho::str delegated_cgroup;
    ssho::vec<unsigned char> modes;
    ssho::str task_id, home, hosted_executable;
    ssho::str directory;
    bool no_login{}, no_profile{};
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
    // The endpoint, not the SSH client process, owns these identifiers.
    ssho::str shell_name;
    virtual ssho::u32 process_id() const { return 0; }
    virtual ssho::str directory() const { return {}; }
    virtual ssho::str foreground_name() { return {}; }
    virtual void watch(waits &, bool readable, bool writable) = 0;
    virtual ssho::result<read_result> read(std::span<std::byte> output) = 0;
    virtual ssho::result<ssho::usize> write(ssho::bytes_view input) = 0;
    // End input while preserving the output side until the child exits.
    virtual ssho::result<void> close_write() = 0;
    virtual ssho::result<void> resize(size value) = 0;
    virtual ssho::result<void> signal(ssho::str_view name) = 0;
    virtual ssho::result<wait_result> wait() = 0;
    virtual ssho::result<void> close() = 0;
};

ssho::result<void> prepare_directory(spawn_options &options);
ssho::result<ssho::box<session>> start_local(ssho::csio::io_context &, const spawn_options &options);

} // namespace pty
