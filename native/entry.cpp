#include <windows.h>

extern "C" BOOL WINAPI FspDllMain(HINSTANCE, DWORD, LPVOID);
extern "C" BOOL WINAPI WinDivertDllEntry(HANDLE, DWORD, LPVOID);

BOOL WINAPI DllMain(HINSTANCE module, DWORD reason, LPVOID reserved)
{
    if (reason == DLL_PROCESS_ATTACH || reason == DLL_THREAD_ATTACH)
        return FspDllMain(module, reason, reserved) &&
               WinDivertDllEntry(module, reason, reserved);

    WinDivertDllEntry(module, reason, reserved);
    return FspDllMain(module, reason, reserved);
}
