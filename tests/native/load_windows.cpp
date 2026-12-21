#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include <winfsp/winfsp.h>
#include <doctest/doctest.h>

TEST_CASE("load-native: bundled WinFsp runtime") {
    UINT32 version{};
    REQUIRE(NT_SUCCESS(FspVersion(&version)));
    CHECK(version == 0x00020002);
    CHECK(FspSxsIdent()[0] == L'\0');
}
