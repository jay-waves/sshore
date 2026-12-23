#pragma once

#include "pool_backend.hpp"
#include <fstream>

namespace ssho {
// Capture workers are separate processes. Kernel objects own the leases so a
// crash cannot leave an address busy. The registry only records lookup hints.
class tunnel_pool : private pool_backend {
    struct leases {
        lease address, tcp, udp;
    } held;

public:
    u32 acquire(const str &resource, u8 mask, u32 pinned = 0,
                const path &dir = state_dir()) {
        std::filesystem::create_directories(dir);
        auto guard = serialize(dir);
        // Roll back partial claims before releasing the registry lock on any failure.
        leases pending_leases;
        auto &[address, tcp, udp] = pending_leases;
        const auto registry = dir / "routes";
        u32 cursor = 0, slot = 0;
        hash_map<u32, str> routes;
        if (std::filesystem::exists(registry)) {
            std::ifstream in(registry);
            if (!(in >> cursor))
                throw std::runtime_error("Cannot read tunnel address cursor");
            u32 id;
            str key;
            while (in >> id >> key) {
                auto live = claim(dir, id, lane::address, true);
                if (!live)
                    continue;
                routes.emplace(id, key);
                if (key == resource) {
                    slot = id;
                    address = std::move(live);
                }
            }
        }
        if (address && pinned && pinned != slot)
            throw std::runtime_error("Tunnel address changed during reconnect");
        if (!address) {
            constexpr u32 capacity = 65534;
            for (u32 i = 0; i < (pinned ? 1u : capacity); ++i) {
                slot = pinned ? pinned : cursor % capacity + 1;
                if (!pinned)
                    cursor = slot;
                if (routes.contains(slot))
                    continue;
                address = claim(dir, slot, lane::address);
                if (address)
                    break;
            }
            if (!address)
                throw std::runtime_error("No free tunnel address");
            routes.emplace(slot, resource);
        }
        if (((mask & 1) && !(tcp = claim(dir, slot, lane::tcp))) ||
            ((mask & 2) && !(udp = claim(dir, slot, lane::udp))))
            throw std::runtime_error("Tunnel protocol already active at this address");

        const auto pending = dir / "routes.new";
        std::ofstream out(pending);
        out.exceptions(std::ios::failbit | std::ios::badbit);
        out << cursor << '\n';
        for (const auto &[id, key] : routes)
            out << id << ' ' << key << '\n';
        out.close();
        std::filesystem::rename(pending, registry);
        held = std::move(pending_leases);
        return slot;
    }
};
} // namespace ssho
