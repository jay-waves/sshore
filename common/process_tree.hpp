#pragma once

#include "types.hpp"

namespace ssho {

// One owner per task. Serialize calls and reap the leader separately.
// close() terminates descendants and waits for the tree to empty.
class process_tree {
public:
    process_tree();
    ~process_tree();
    process_tree(const process_tree &) = delete;
    process_tree &operator=(const process_tree &) = delete;

#ifdef _WIN32
    // Keep the job alive through CreateProcessW.
    result<void> attach(void *startup_attributes);
    str companion_name(u32 leader) const;
#else
    static result<str> delegated_cgroup();
    result<void> create(const str &delegated_parent = {});
    // clone3 into the cgroup. Returns zero in the child.
    result<int> clone_child();
#endif
    result<void> kill(unsigned exit_code = 137);
    result<void> wait_empty();
    result<void> close();

private:
    struct state;
    std::unique_ptr<state> impl;
};

} // namespace ssho
