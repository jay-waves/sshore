#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include <doctest/doctest.h>
#include "windows/volume_path.hpp"

using namespace ssho;

TEST_CASE("mount-mirror: Windows device names and ordinary filenames") {
    for (auto name : {L"CONIN$", L"conout$", L"NUL .txt", L"LPT1 .log"})
        CHECK_FALSE(valid_component(name));
    for (auto name : {L"console.txt", L"report 1.txt", L"LPT10.log"})
        CHECK(valid_component(name));
}

TEST_CASE("mount-mirror: validate Windows paths before RPC") {
    CHECK(valid_volume_path(L"\\"));
    CHECK(valid_volume_path(L"\\c\\Work\\Ab"));
    for (auto path : {L"relative", L"\\..\\outside", L"\\NUL.txt", L"\\c\\com1",
                      L"\\data:stream", L"\\tail.", L"\\a\\\\b"})
        CHECK_FALSE(valid_volume_path(path));
}
