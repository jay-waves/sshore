include(FetchContent)
FetchContent_Declare(doctest
    URL https://codeload.github.com/doctest/doctest/tar.gz/refs/tags/v2.4.12
    URL_HASH SHA256=73381c7aa4dee704bd935609668cf41880ea7f19fa0504a200e13b74999c2d70
    EXCLUDE_FROM_ALL)
FetchContent_MakeAvailable(doctest)

add_executable(ssho-native-tests mount_cache.cpp mount_path.cpp mount_transport.cpp
    mount_snappy.cpp tunnel_datagram.cpp tunnel_relay.cpp pty_wire.cpp ../../pty/wire.cpp
    ../../mount/snappy_frame.cpp)
target_include_directories(ssho-native-tests PRIVATE ../../mount ../../tunnel)
target_link_libraries(ssho-native-tests PRIVATE
    ssho-transport snappy crc32c doctest::doctest_with_main unordered_dense::unordered_dense)

if(WIN32)
    target_sources(ssho-native-tests PRIVATE
        mount_mirror_windows.cpp divert_batch_windows.cpp load_windows.cpp)
    target_link_libraries(ssho-native-tests PRIVATE WinFsp)
else()
    target_include_directories(ssho-native-tests PRIVATE ../../tunnel/linux)
    target_sources(ssho-native-tests PRIVATE tunnel_pool_linux.cpp)
endif()

include("${doctest_SOURCE_DIR}/scripts/cmake/doctest.cmake")
doctest_discover_tests(ssho-native-tests)
