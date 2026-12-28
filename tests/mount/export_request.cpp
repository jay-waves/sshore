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
        rejects(rpc::code::denied, [&] { relative_path(name); });
    }
    rejects(rpc::code::denied, [] { relative_path(str_view("a\0b", 3)); });
}

TEST_CASE("mount-export: open flags select creation mode and error status") {
    using export_fs::creation;
    CHECK(creation_mode(rpc::read) == creation::open_existing);
    CHECK(creation_mode(rpc::write | rpc::truncate) == creation::open_existing);
    CHECK(creation_mode(rpc::write | rpc::append | rpc::create) == creation::if_needed);
    CHECK(creation_mode(rpc::write | rpc::create | rpc::exclusive) == creation::only_if_not_exist);
    for (auto flag : {rpc::append, rpc::create, rpc::truncate})
        rejects(rpc::code::denied, [=] { creation_mode(rpc::read | flag); });
    for (auto flags : {0u, rpc::write | rpc::exclusive, rpc::read | 0x80000000u})
        rejects(rpc::code::unsupported, [=] { creation_mode(flags); });
}
} // namespace
