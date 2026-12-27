include(FetchContent)
FetchContent_Declare(doctest
    URL https://codeload.github.com/doctest/doctest/tar.gz/refs/tags/v2.4.12
    URL_HASH SHA256=73381c7aa4dee704bd935609668cf41880ea7f19fa0504a200e13b74999c2d70
    EXCLUDE_FROM_ALL)
FetchContent_MakeAvailable(doctest)

add_executable(ssho-native-tests)
target_link_libraries(ssho-native-tests PRIVATE ssho-transport doctest::doctest_with_main)
add_subdirectory(mount)
add_subdirectory(benchmarks)
add_subdirectory(tunnel)
add_subdirectory(integration)

include("${doctest_SOURCE_DIR}/scripts/cmake/doctest.cmake")
doctest_discover_tests(ssho-native-tests)
