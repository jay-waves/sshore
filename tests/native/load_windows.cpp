#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include <doctest/doctest.h>
#include "types.hpp"
#include <type_traits>
#include <windows.h>

TEST_CASE("load-native: DLL exports and WinFsp ABI") {
    ssho::box<std::remove_pointer_t<HMODULE>, decltype(&FreeLibrary)> dll(
        LoadLibraryW(SSHO_NATIVE_DLL), FreeLibrary);
    const auto error = GetLastError();
    REQUIRE_MESSAGE(dll, "LoadLibraryW failed with error ", error);

    using check_fn = BOOL (*)(size_t);
    auto check = reinterpret_cast<check_fn>(GetProcAddress(dll.get(), "ssho_fsp_check"));
    REQUIRE(check != nullptr);
    CHECK(check(88));
    CHECK_FALSE(check(96));
    CHECK_FALSE(check(0));
    CHECK(GetProcAddress(dll.get(), "FspFileSystemCreate") == nullptr);
    CHECK(GetProcAddress(dll.get(), "WinDivertOpen") == nullptr);

    for (auto name : {"ssho_fsp_add_entries", "ssho_fsp_mount", "ssho_fsp_unmount",
                      "ssho_routes_create", "ssho_routes_destroy", "ssho_routes_host",
                      "ssho_routes_claim", "ssho_divert_pump_flows", "ssho_divert_send_udp",
                      "ssho_divert_open", "ssho_divert_receive_batch", "ssho_divert_send",
                      "ssho_divert_shutdown", "ssho_divert_close"}) {
        CAPTURE(name);
        CHECK(GetProcAddress(dll.get(), name) != nullptr);
    }
    CHECK(FreeLibrary(dll.release()));
}
