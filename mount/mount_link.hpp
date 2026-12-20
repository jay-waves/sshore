#pragma once
#include "ssh_fwd.hpp"
#include "types.hpp"
#include <mutex>

namespace ssho {
// A null channel means the SSH peer supplied stdin/stdout. Only the main
// thread reads. Disk workers and the watcher may publish complete replies.
class export_link {
    ssh_channel_struct *channel;
    std::mutex io;
    bool managed;
    bool announced{};
    bool write_failed{};
    void read_diagnostics();

public:
    explicit export_link(ssh_channel_struct *ch = nullptr, bool supervised = false)
        : channel(ch), managed(supervised) {}
    bool read(char *, u32);
    void write(str_view);
    bool announce(str_view point);
    int finish();
};
bool mount_stopped();
}
