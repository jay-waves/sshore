#pragma once

#include "divert_batch.h"
#include <windows.h>

namespace ssho::divert {
struct routes;
HANDLE divert_open(const char *filter, int16_t priority);
DWORD pump_flows(HANDLE handle, routes *routes, uint8_t *data, size_t capacity,
                             datagram *received, unsigned *count);
DWORD send_udp(HANDLE handle, routes *routes, size_t lane, divert_reply *const *items,
                           size_t count);
BOOL divert_shutdown(HANDLE handle);
BOOL divert_close(HANDLE handle);
routes *routes_create();
void routes_destroy(routes *routes);
void routes_host(routes *routes, uint32_t ip, uint16_t relay);
unsigned routes_claim(routes *routes, uint32_t ip, uint16_t port, BOOL finish);
} // namespace ssho::divert
