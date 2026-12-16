#include <Windows.h>
#define SSHO_COREPTY_BUILD
#include "corepty.h"
#include "libconpty/winconpty.h"
#include "libcorepty/conpty.hpp"
#include <memory>
#include <thread>

// Internal helper from the pinned conpty_static target.
namespace console {
DWORD open_con_drv_handles(win32::handle &, win32::handle &) noexcept;
}

namespace {
struct session : PseudoConsole {
    win32::handle reference, signal, process;
    std::thread worker;
    HRESULT result = S_OK;
};
} // namespace

// Borrow synchronous pipe ends. Use the returned token only as the process
// creation attribute and with the three entry points in this DLL.
extern "C" __declspec(dllexport) HRESULT WINAPI core_pty_open(COORD size, HANDLE in, HANDLE out,
                                                              HPCON *token) try {
    if (!token || size.X <= 0 || size.Y <= 0)
        return E_INVALIDARG;
    *token = nullptr;
    auto p = std::make_unique<session>();
    win32::handle server, reader;
    if (auto e = console::open_con_drv_handles(server, p->reference))
        return HRESULT_FROM_WIN32(e);
    if (!SetHandleInformation(server.get(), HANDLE_FLAG_INHERIT, 0) ||
        !CreatePipe(reader.put(), p->signal.put(), nullptr, 0))
        return HRESULT_FROM_WIN32(GetLastError());
    p->process = win32::duplicate_self();
    p->hSignal = p->signal.get();
    p->hPtyReference = p->reference.get();
    p->hConPtyProcess = p->process.get();
    win32::event event{win32::create_tag, true, false};
    corehost::coreio::set_server_info(server.view(), event.view());
    p->worker = std::thread([s = p.get(), size, server = std::move(server),
                             reader = std::move(reader), ready = win32::handle{event.release()},
                             input = win32::duplicate_handle(win32::handle_view{in}),
                             output = win32::duplicate_handle(win32::handle_view{out})] {
        try {
            corehost::coreio::process_registry processes;
            corehost::corepty::conpty_entry(server.view(), processes, ready.view(), input.view(),
                                            output.view(), reader.view(),
                                            corehost::interop::to_cell_extent(size.X, size.Y),
                                            false, corehost::config::default_text_measurement);
        } catch (...) {
            s->result = E_FAIL;
        }
    });
    *token = static_cast<PseudoConsole *>(p.release());
    return S_OK;
} catch (win32::error e) {
    return HRESULT_FROM_WIN32(static_cast<DWORD>(e));
} catch (...) {
    return E_FAIL;
}

extern "C" __declspec(dllexport) HRESULT WINAPI core_pty_resize(HPCON token, COORD size) {
    if (!token || size.X <= 0 || size.Y <= 0)
        return E_INVALIDARG;
    auto p = static_cast<PseudoConsole *>(token);
    const USHORT msg[] = {PTY_SIGNAL_RESIZE_WINDOW, USHORT(size.X), USHORT(size.Y)};
    return WriteFile(p->hSignal, msg, sizeof(msg), nullptr, nullptr)
               ? S_OK
               : HRESULT_FROM_WIN32(GetLastError());
}

// Close once, after the client exits. Keep draining output until EOF.
extern "C" __declspec(dllexport) HRESULT WINAPI core_pty_close(HPCON token) {
    if (!token)
        return E_INVALIDARG;
    std::unique_ptr<session> p(static_cast<session *>(static_cast<PseudoConsole *>(token)));
    p->reference.clear();
    p->signal.clear();
    p->worker.join();
    return p->result;
}
