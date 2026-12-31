#pragma once

#if defined(SSHO_TRACE) && !defined(NDEBUG)
#include <cstdint>

namespace ssho::probe {
enum stage : unsigned { rpc = 1, exporter, ssh_wait, yamux, tcp_relay, udp_relay, udp_queue, udp_drop };
}

#if defined(__linux__)
#include <sys/sdt.h>
#define SSHO_PROBE(event, stage, op, id, value) \
    STAP_PROBE4(ssho, event, unsigned(::ssho::probe::stage), static_cast<unsigned>(op), \
                static_cast<unsigned>(id), static_cast<std::uint64_t>(value))
#elif defined(_WIN32)
namespace ssho::probe {
enum class phase : unsigned { begin, end, sample };
void emit(phase event, stage group, unsigned op, unsigned id, std::uint64_t value) noexcept;
}
#define SSHO_PROBE(event, stage, op, id, value) \
    ::ssho::probe::emit(::ssho::probe::phase::event, ::ssho::probe::stage, \
                        static_cast<unsigned>(op), static_cast<unsigned>(id), \
                        static_cast<std::uint64_t>(value))
#endif
#endif

#ifndef SSHO_PROBE
#define SSHO_PROBE(event, stage, op, id, value) ((void)0)
#endif
