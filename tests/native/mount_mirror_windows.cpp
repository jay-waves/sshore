#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include <doctest/doctest.h>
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

TEST_CASE("mount-mirror: Windows device names and ordinary filenames") {
    for (auto name : {L"CONIN$", L"conout$", L"NUL .txt", L"LPT1 .log"})
        CHECK_FALSE(valid_component(name));
    for (auto name : {L"console.txt", L"report 1.txt", L"LPT10.log"})
        CHECK(valid_component(name));
}

TEST_CASE("mount-mirror: drive roots and invalid paths") {
    volume_mirror win("/C:/Work", true, true);
    REQUIRE(win.resolve("/").child == "c");
    REQUIRE(win.resolve("/C").child == "Work");
    REQUIRE(win.resolve("/c/WORK").path == "/");
    REQUIRE(win.resolve("/C/work/Ab", true).path == "/Ab");
    REQUIRE(rejected(win, "/", mirror_error::denied));
    REQUIRE(rejected(win, "/c", mirror_error::denied));
    REQUIRE(rejected(win, "/c/work", mirror_error::denied));
    REQUIRE(rejected(win, "/c/work2", mirror_error::missing));
    for (auto name : {"../outside", "NUL.txt", "com1", "data:stream", "tail.", "a//b"}) {
        CAPTURE(name);
        CHECK(rejected(win, std::string("/c/work/") + name, mirror_error::invalid));
    }
}

TEST_CASE("mount-mirror: UNC and case-sensitive host paths") {
    volume_mirror unc("/unc/nas/share", true, true);
    REQUIRE(unc.resolve("/UNC/NAS").child == "share");
    REQUIRE(unc.resolve("/unc/nas/share/file").path == "/file");
    volume_mirror linux_host("/srv/Work", true, false);
    REQUIRE(rejected(linux_host, "/srv/work", mirror_error::missing));
    REQUIRE(linux_host.resolve("/srv/Work/file").path == "/file");
    volume_mirror drives("/", true, true);
    REQUIRE(drives.resolve("/c/file").path == "/c:/file");
    REQUIRE(drives.resolve("/unc/nas").path == "/unc/nas");
    volume_mirror direct("/srv/Work", false, false);
    CHECK(direct.resolve("/file").path == "/file");
}
