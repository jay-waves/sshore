#include "probes.hpp"
#include <windows.h>
#include <TraceLoggingProvider.h>

namespace ssho::probe {
namespace {
TRACELOGGING_DEFINE_PROVIDER(provider, "ssho.Worker",
    (0x70627cb1, 0x53dd, 0x42d8, 0xb6, 0xd7, 0x0e, 0x1a, 0xe9, 0x04, 0x30, 0x66));

struct registration {
    registration() { TraceLoggingRegister(provider); }
    ~registration() { TraceLoggingUnregister(provider); }
} lifetime;

template<std::uint64_t keyword>
void write(phase event, stage group, unsigned op, unsigned id, std::uint64_t value) noexcept {
    TraceLoggingWrite(provider, "Worker",
        TraceLoggingKeyword(keyword),
        TraceLoggingUInt32(static_cast<unsigned>(event), "Phase"),
        TraceLoggingUInt32(group, "Stage"),
        TraceLoggingUInt32(op, "Operation"),
        TraceLoggingUInt32(id, "Id"),
        TraceLoggingUInt64(value, "Value"));
}
} // namespace

void emit(phase event, stage group, unsigned op, unsigned id, std::uint64_t value) noexcept {
    if (group <= exporter) write<1>(event, group, op, id, value);
    else if (group <= yamux) write<2>(event, group, op, id, value);
    else if (group <= udp_relay) write<4>(event, group, op, id, value);
    else write<8>(event, group, op, id, value);
}
} // namespace ssho::probe
