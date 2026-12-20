#pragma once

#include <windows.h>

#ifdef __cplusplus
extern "C" {
#endif

// in and out are synchronous byte-pipe handles owned by the caller.
// core_pty_open duplicates both handles before returning. The token is opaque
// and is valid only in the process that created it.
#ifdef SSHO_COREPTY_BUILD
#define SSHO_COREPTY_API __declspec(dllexport)
#else
#define SSHO_COREPTY_API __declspec(dllimport)
#endif

SSHO_COREPTY_API HRESULT WINAPI core_pty_open(COORD size, HANDLE in, HANDLE out, HPCON *token);

// Resize the console maintained by CoreHost. No resize pipe or redraw trick
// is needed by the caller.
SSHO_COREPTY_API HRESULT WINAPI core_pty_resize(HPCON token, COORD size);

// Close exactly once, after child process handles and client pipe handles are
// closed. This waits for CoreHost's session threads to finish.
SSHO_COREPTY_API HRESULT WINAPI core_pty_close(HPCON token);

#ifdef __cplusplus
}
#endif
