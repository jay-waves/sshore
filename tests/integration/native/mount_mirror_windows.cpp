#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "mount_mirror_windows.hpp"

using namespace ssho;

static bool rejected(const volume_mirror &m, std::string_view path, mirror_error expected) {
    try {
        m.resolve(path, true);
    } catch (mirror_error e) {
        return e == expected;
    }
    return false;
}

int main() {
    volume_mirror win("/C:/Work", true, true);
    if (win.resolve("/").child != "c" || win.resolve("/C").child != "Work" ||
        win.resolve("/c/WORK").path != "/" || win.resolve("/C/work/Ab", true).path != "/Ab")
        return 1;
    if (!rejected(win, "/", mirror_error::denied) || !rejected(win, "/c", mirror_error::denied) ||
        !rejected(win, "/c/work", mirror_error::denied) ||
        !rejected(win, "/c/work2", mirror_error::missing))
        return 2;
    for (auto name : {"../outside", "NUL.txt", "com1", "data:stream", "tail.", "a//b"})
        if (!rejected(win, std::string("/c/work/") + name, mirror_error::invalid))
            return 3;
    volume_mirror unc("/unc/nas/share", true, true);
    if (unc.resolve("/UNC/NAS").child != "share" || unc.resolve("/unc/nas/share/file").path != "/file")
        return 4;
    volume_mirror linux_host("/srv/Work", true, false);
    if (!rejected(linux_host, "/srv/work", mirror_error::missing) ||
        linux_host.resolve("/srv/Work/file").path != "/file")
        return 5;
    volume_mirror drives("/", true, true);
    if (drives.resolve("/c/file").path != "/c:/file" || drives.resolve("/unc/nas").path != "/unc/nas")
        return 6;
    volume_mirror direct("/srv/Work", false, false);
    return direct.resolve("/file").path == "/file" ? 0 : 7;
}
