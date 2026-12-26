#include "mount_protocol.hpp"
#include "windows/windows_root.hpp"
#include <doctest/doctest.h>

using namespace ssho;

TEST_CASE("mount-path: Windows drives plus UNC and WSL roots round trip") {
    struct example { const char *input, *native, *wire; };
    for (const auto &[input, native, wire] : {
             example{R"(D:\team\src)", "D:/team/src", "/D:/team/src"},
             example{"/D:", "D:/", "/D:"},
             example{R"(\\?\D:\)", "D:/", "/D:"},
             example{R"(\\nas\share)", "//nas/share", "/unc/nas/share"},
             example{R"(\\?\UNC\nas\share\team)", "//nas/share/team", "/unc/nas/share/team"},
             example{"/wsl.localhost/Ubuntu/home", "//wsl.localhost/Ubuntu/home", "/unc/wsl.localhost/Ubuntu/home"},
             example{R"(\\wsl$\Ubuntu\home)", "//wsl$/Ubuntu/home", "/unc/wsl$/Ubuntu/home"}}) {
        CAPTURE(input);
        CHECK(windows_root(input) == native);
        CHECK(windows_wire_root(input) == wire);
        CHECK(windows_root(wire) == native);
    }
    CHECK(windows_root("src") == "src");
}

TEST_CASE("mount-path: reject ambiguous volumes and Windows device namespaces") {
    for (auto input : {"D:relative", "/D:relative", "//nas", "/unc/nas/", "/unc/nas/..",
                       "//./pipe/name", "//?/GLOBALROOT/Device", "/x:/file:stream", "/unknown"}) {
        CAPTURE(input);
        CHECK_THROWS_AS(windows_root(input), std::invalid_argument);
    }
}

TEST_CASE("mount-watch: subscriptions require canonical absolute paths") {
    CHECK(valid_export_path("/"));
    CHECK(valid_export_path("/" + str(max_root - 1, 'a')));
    CHECK_FALSE(valid_export_path("/" + str(max_root, 'a')));
    CHECK_FALSE(valid_export_path(str_view("/a\0b", 4)));
    for (auto path : {"", "relative", "/a/..", "/./a", "//a", "/a/"})
        CHECK_FALSE(valid_export_path(path));
}
