#include <windows.h>
#include <cstdio>

int wmain(int argc, wchar_t **argv)
{
    HMODULE dll = argc == 2 ? LoadLibraryW(argv[1]) : nullptr;
    if (!dll) {
        std::fprintf(stderr, "LoadLibraryW failed (%lu)\n", GetLastError());
        return 1;
    }
    using Version = LONG (*)(UINT32 *);
    auto version = reinterpret_cast<Version>(GetProcAddress(dll, "FspVersion"));
    UINT32 value = 0;
    bool ok = version && version(&value) == 0 && value == 0x00020002 &&
              GetProcAddress(dll, "FspFileSystemCreate") &&
              GetProcAddress(dll, "WinDivertOpen") &&
              GetProcAddress(dll, "WinDivertHelperCalcChecksums");
    if (!ok)
        std::fprintf(stderr, "Missing DLL export or unexpected WinFsp version (0x%x)\n", value);
    return FreeLibrary(dll) && ok ? 0 : 1;
}
