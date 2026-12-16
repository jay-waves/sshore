#include <windows.h>

extern "C" {
HINSTANCE dll_instance = nullptr;
}

BOOL WINAPI DllMain(HINSTANCE module, DWORD reason, LPVOID reserved) {
    if (reason == DLL_PROCESS_ATTACH)
        dll_instance = module;
    return TRUE;
}
