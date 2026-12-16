#include <dll/sxs.c>

// WinFsp drivers share the unsuffixed control device links. Only one can
// run at a time. Keep the bundled identifier when no driver is active.
static VOID select_running_driver(PVOID context, PWSTR name, BOOLEAN running) {
    if (!running)
        return;
    PWSTR suffix = wcschr(name, L'+');
    if (!suffix)
        FspSxsIdentBuf[0] = FspSxsIdentBuf[1] = 0;
    else if (lstrlenW(suffix) < ARRAYSIZE(FspSxsIdentBuf))
        lstrcpyW(FspSxsIdentBuf, suffix);
}

// Called once before the first filesystem is created.
BOOL ssho_select_driver(void) {
    if (wcscmp(FspSxsIdent(), L"ssho") != 0)
        return FALSE;
    FspFsctlEnumServices(select_running_driver, 0);
    return TRUE;
}
