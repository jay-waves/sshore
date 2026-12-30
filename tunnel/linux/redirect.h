#include <linux/types.h>

struct config_value {
    __u32 listen_ip4;
    __u16 listen_port;
    __u32 uid;
};

struct original_value {
    __u8 addr[16];
    __u16 port;
    __u8 family;
    __u8 protocol;
    __u32 pid;
    __u64 cgroup_id;
};

struct udp_route {
    __u64 cookie;
    struct original_value original;
};

struct tuple_key {
    __u8 addr[16];
    __u16 port;
    __u8 family;
    __u8 protocol;
    __u8 pad[4];
};
