#include <cstdio>
#include <windows.h>

int wmain(int argc, wchar_t **argv) {
    HMODULE dll = argc == 2 ? LoadLibraryW(argv[1]) : nullptr;
    if (!dll) {
        std::fprintf(stderr, "LoadLibraryW failed (%lu)\n", GetLastError());
        return 1;
    }
    using check = BOOL (*)(size_t);
    auto check = reinterpret_cast<check>(GetProcAddress(dll, "ssho_fsp_check"));
    bool ok =
        check && check(88) && !check(96) && !check(0) &&
        !GetProcAddress(dll, "FspFileSystemCreate") &&
        GetProcAddress(dll, "ssho_fsp_add_entries") && GetProcAddress(dll, "ssho_fsp_mount") &&
        GetProcAddress(dll, "ssho_fsp_unmount") && GetProcAddress(dll, "ssho_routes_create") &&
        GetProcAddress(dll, "ssho_routes_destroy") && GetProcAddress(dll, "ssho_routes_host") &&
        GetProcAddress(dll, "ssho_routes_claim") && GetProcAddress(dll, "ssho_divert_pump_flows") &&
        GetProcAddress(dll, "ssho_divert_send_udp") && GetProcAddress(dll, "ssho_divert_open") &&
        GetProcAddress(dll, "ssho_divert_receive_batch") &&
        GetProcAddress(dll, "ssho_divert_send") && GetProcAddress(dll, "ssho_divert_shutdown") &&
        GetProcAddress(dll, "ssho_divert_close") && !GetProcAddress(dll, "WinDivertOpen");
    if (!ok)
        std::fprintf(stderr, "Unexpected DLL exports, ABI, service identifier or WinFsp version\n");
    return FreeLibrary(dll) && ok ? 0 : 1;
}
