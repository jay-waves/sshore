#include <windows.h>

extern "C" {
HINSTANCE DllInstance = nullptr;
}

BOOL WINAPI DllMain(HINSTANCE module, DWORD reason, LPVOID reserved) {
    if (reason == DLL_PROCESS_ATTACH)
        DllInstance = module;
    return TRUE;
}
