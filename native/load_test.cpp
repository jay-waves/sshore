#include <windows.h>
#include <cstdio>
#include <cwchar>

int wmain(int argc, wchar_t **argv)
{
    HMODULE dll = argc == 2 ? LoadLibraryW(argv[1]) : nullptr;
    if (!dll) {
        std::fprintf(stderr, "LoadLibraryW failed (%lu)\n", GetLastError());
        return 1;
    }
    using Version = LONG (*)(UINT32 *);
    auto version = reinterpret_cast<Version>(GetProcAddress(dll, "FspVersion"));
    using Ident = const wchar_t *(*)();
    auto ident = reinterpret_cast<Ident>(GetProcAddress(dll, "FspSxsIdent"));
    UINT32 value = 0;
    bool ok = ident && std::wcscmp(ident(), L"ssho") == 0 &&
              version && version(&value) == 0 && value == 0x00020002 &&
              GetProcAddress(dll, "SshoFspMount") &&
              GetProcAddress(dll, "SshoFspUnmount") &&
              GetProcAddress(dll, "SshoDivertOpen") &&
              GetProcAddress(dll, "SshoDivertReceive") &&
              GetProcAddress(dll, "SshoDivertSend") &&
              GetProcAddress(dll, "SshoDivertShutdown") &&
              GetProcAddress(dll, "SshoDivertClose") &&
              !GetProcAddress(dll, "WinDivertOpen");
    if (!ok)
        std::fprintf(stderr, "Unexpected DLL exports, service identifier or WinFsp version (0x%x)\n", value);
    return FreeLibrary(dll) && ok ? 0 : 1;
}
