#include <windows.h>
#include <cstdio>

int wmain(int argc, wchar_t **argv)
{
    HMODULE dll = argc == 2 ? LoadLibraryW(argv[1]) : nullptr;
    if (!dll) {
        std::fprintf(stderr, "LoadLibraryW failed (%lu)\n", GetLastError());
        return 1;
    }
    using Check = BOOL (*)(size_t);
    auto check = reinterpret_cast<Check>(GetProcAddress(dll, "SshoFspCheck"));
    bool ok = check && check(88) && !check(96) && !check(0) &&
              !GetProcAddress(dll, "FspFileSystemCreate") &&
              GetProcAddress(dll, "SshoFspAddEntries") &&
              GetProcAddress(dll, "SshoFspMount") &&
              GetProcAddress(dll, "SshoFspUnmount") &&
              GetProcAddress(dll, "SshoRoutesCreate") &&
              GetProcAddress(dll, "SshoRoutesDestroy") &&
              GetProcAddress(dll, "SshoRoutesHost") &&
              GetProcAddress(dll, "SshoRoutesClaim") &&
              GetProcAddress(dll, "SshoDivertPumpFlows") &&
              GetProcAddress(dll, "SshoDivertSendUDP") &&
              GetProcAddress(dll, "SshoDivertOpen") &&
              GetProcAddress(dll, "SshoDivertReceiveBatch") &&
              GetProcAddress(dll, "SshoDivertSend") &&
              GetProcAddress(dll, "SshoDivertShutdown") &&
              GetProcAddress(dll, "SshoDivertClose") &&
              !GetProcAddress(dll, "WinDivertOpen");
    if (!ok)
        std::fprintf(stderr, "Unexpected DLL exports, ABI, service identifier or WinFsp version\n");
    return FreeLibrary(dll) && ok ? 0 : 1;
}
