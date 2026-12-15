#define WINDIVERTEXPORT extern
#include <windivert.h>
#include <cstdint>
#include <cstring>

// Matches tun.divertPacket. Go copies the routing context for delayed UDP
// replies but never interprets the driver's bitfields or stores native pointers.
struct Packet {
    uint64_t address[10];
    uint32_t length;
    uint32_t rewrite;
};
static_assert(sizeof(Packet) == 88 && sizeof(WINDIVERT_ADDRESS) == sizeof(Packet::address));
constexpr UINT batchLimit = 64;
static_assert(batchLimit <= WINDIVERT_BATCH_MAX);

#define API extern "C" __declspec(dllexport)

API HANDLE SshoDivertOpen(const char *filter, int16_t priority)
{
    return WinDivertOpen(filter, WINDIVERT_LAYER_NETWORK, priority, 0);
}

// WinDivert returns concatenated IP packets and one address per packet.
static constexpr UINT packetLength(const uint8_t *p, UINT remaining)
{
    if (remaining < 20)
        return 0;
    UINT length;
    if (p[0] >> 4 == 4) {
        const UINT header = (p[0] & 15) * 4;
        length = (p[2] << 8) | p[3];
        if (header < 20 || length < header)
            return 0;
    } else if (p[0] >> 4 == 6) {
        length = 40 + (p[4] << 8) + p[5];
    } else {
        return 0;
    }
    return length <= remaining ? length : 0;
}

static_assert([] {
    constexpr uint8_t v4[36] = {0x46, 0, 0, 36};
    constexpr uint8_t v6[56] = {0x60, 0, 0, 0, 0, 16};
    constexpr uint8_t invalid[20] = {0x44, 0, 0, 20};
    return packetLength(v4, 36) == 36 && !packetLength(v4, 35) &&
           packetLength(v6, 56) == 56 && !packetLength(v6, 55) && !packetLength(invalid, 20);
}());

// All calls are synchronous. Sizes at the ABI boundary count bytes and packets,
// while WinDivert uses bytes for both buffers.
API DWORD SshoDivertReceiveBatch(HANDLE handle, uint8_t *data, size_t capacity,
                            Packet *packets, size_t slots, UINT *bytes, UINT *count)
{
    if (!capacity || capacity > UINT32_MAX || !slots || slots > batchLimit)
        return ERROR_INVALID_PARAMETER;
    WINDIVERT_ADDRESS addresses[batchLimit];
    UINT size = static_cast<UINT>(slots * sizeof(WINDIVERT_ADDRESS));
    if (!WinDivertRecvEx(handle, data, static_cast<UINT>(capacity), bytes, 0,
                         addresses, &size, nullptr))
        return GetLastError();
    if (!*bytes || *bytes > capacity || !size || size % sizeof(WINDIVERT_ADDRESS) ||
        size > slots * sizeof(WINDIVERT_ADDRESS))
        return ERROR_INVALID_DATA;

    *count = static_cast<UINT>(size / sizeof(WINDIVERT_ADDRESS));
    UINT offset = 0;
    for (UINT i = 0; i < *count; ++i) {
        const UINT length = packetLength(data + offset, *bytes - offset);
        if (!length)
            return ERROR_INVALID_DATA;
        offset += length;
        std::memcpy(packets[i].address, &addresses[i], sizeof addresses[i]);
        packets[i].length = length;
        packets[i].rewrite = 0;
    }
    return offset == *bytes ? ERROR_SUCCESS : ERROR_INVALID_DATA;
}

API DWORD SshoDivertSend(HANDLE handle, uint8_t *data, size_t bytes,
                         const Packet *packets, size_t count)
{
    if (!bytes || bytes > UINT32_MAX || !count || count > batchLimit)
        return ERROR_INVALID_PARAMETER;
    WINDIVERT_ADDRESS addresses[batchLimit];
    size_t offset = 0;
    for (size_t i = 0; i < count; ++i) {
        const auto &packet = packets[i];
        if (!packet.length || packet.length > bytes - offset)
            return ERROR_INVALID_DATA;
        auto &address = addresses[i];
        std::memcpy(&address, packet.address, sizeof address);
        if (packet.rewrite) {
            address.Outbound = 1;
            if (!WinDivertHelperCalcChecksums(data + offset, packet.length, &address, 0))
                return ERROR_INVALID_DATA;
        }
        offset += packet.length;
    }
    if (offset != bytes)
        return ERROR_INVALID_DATA;
    UINT sent = 0;
    if (!WinDivertSendEx(handle, data, static_cast<UINT>(bytes), &sent, 0, addresses,
                         static_cast<UINT>(count * sizeof(WINDIVERT_ADDRESS)), nullptr))
        return GetLastError();
    return sent == bytes ? ERROR_SUCCESS : ERROR_WRITE_FAULT;
}

API BOOL SshoDivertShutdown(HANDLE handle)
{
    return WinDivertShutdown(handle, WINDIVERT_SHUTDOWN_RECV);
}

API BOOL SshoDivertClose(HANDLE handle)
{
    return WinDivertClose(handle);
}
