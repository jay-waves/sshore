#pragma once

#if defined(__linux__) && defined(SSHO_USDT)
#include <sys/sdt.h>
#include <cstdint>

namespace ssho::probe {
enum stage : unsigned { rpc = 1, exporter, ssh_wait, yamux, tcp_relay, udp_relay };
}

// Match on process, stage, operation and request ID, never on coroutine thread.
#define SSHO_PROBE(event, stage, op, id, bytes) \
    STAP_PROBE4(ssho, event, unsigned(::ssho::probe::stage), static_cast<unsigned>(op), \
                static_cast<unsigned>(id), static_cast<std::uint64_t>(bytes))
#else
#define SSHO_PROBE(event, stage, op, id, bytes) ((void)0)
#endif

#ifdef TRACY_ENABLE
#include <tracy/Tracy.hpp>
#include <cstdint>

// A zone must end before a coroutine suspends. Use plots for completed I/O.
#define SSHO_ZONE(name, value) ZoneScopedN(name); ZoneValue(static_cast<std::uint64_t>(value))
#define SSHO_PLOT(name, value) TracyPlot(name, static_cast<std::int64_t>(value))
#else
#define SSHO_ZONE(name, value) ((void)0)
#define SSHO_PLOT(name, value) ((void)0)
#endif
