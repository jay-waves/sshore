#pragma once
#include "ssh_fwd.hpp"
#include "types.hpp"
#include <mutex>

namespace ssho {
struct mount_request {
    str name;
    bool read_only, stats;
    void send(ssh_channel_struct *) const;
    static mount_request receive();
};

// A null channel means the SSH peer supplied stdin/stdout. Only the main
// thread reads. Disk workers and the watcher may publish complete replies.
class export_link {
    ssh_channel_struct *channel;
    std::mutex io;
    bool managed;
    bool announced{};
    str diagnostic;
    void read_diagnostics();

public:
    explicit export_link(ssh_channel_struct *ch = nullptr, bool supervised = false)
        : channel(ch), managed(supervised) {}
    bool read(char *, u32);
    void write(str_view);
    int finish();
};
bool mount_stopped();
}
