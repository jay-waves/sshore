#include "export_request.hpp"
#include <doctest/doctest.h>

namespace {
using namespace ssho;
using namespace ssho::export_server;

void rejects(u32 code, auto operation) {
    try {
        operation();
        FAIL("request accepted");
    } catch (failure error) {
        CHECK(error.code == code);
    }
}

TEST_CASE("mount-export: normalize relative paths and reject escapes before filesystem access") {
    CHECK(relative_path("") == ".");
    CHECK(relative_path("/") == ".");
    CHECK(relative_path("/sub/./file") == "sub/file");
    CHECK(relative_path("sub//folder/") == "sub/folder");
    for (str_view name : {"../outside", "/../outside", "sub/../file", "//server/path",
                          "C:/dir", R"(sub\file)", "file:stream"}) {
        CAPTURE(name);
        rejects(sfs::code::denied, [&] { relative_path(name); });
    }
    rejects(sfs::code::denied, [] { relative_path(str_view("a\0b", 3)); });
}

TEST_CASE("mount-export: open flags select creation mode and error status") {
    using fio::creation;
    CHECK(creation_mode(sfs::read) == creation::open_existing);
    CHECK(creation_mode(sfs::write | sfs::truncate) == creation::open_existing);
    CHECK(creation_mode(sfs::write | sfs::append | sfs::create) == creation::if_needed);
    CHECK(creation_mode(sfs::write | sfs::create | sfs::exclusive) == creation::only_if_not_exist);
    for (auto flag : {sfs::append, sfs::create, sfs::truncate})
        rejects(sfs::code::denied, [=] { creation_mode(sfs::read | flag); });
    for (auto flags : {0u, sfs::write | sfs::exclusive, sfs::read | 0x80000000u})
        rejects(sfs::code::unsupported, [=] { creation_mode(flags); });
}
} // namespace
