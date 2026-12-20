include(FetchContent)
FetchContent_Declare(doctest
    URL https://codeload.github.com/doctest/doctest/tar.gz/refs/tags/v2.4.12
    URL_HASH SHA256=73381c7aa4dee704bd935609668cf41880ea7f19fa0504a200e13b74999c2d70
    EXCLUDE_FROM_ALL)
FetchContent_MakeAvailable(doctest)

add_executable(ssho-native-tests mount_cache.cpp mount_path.cpp mount_transport.cpp
    mount_snappy.cpp tunnel_datagram.cpp
    "${PROJECT_SOURCE_DIR}/tunnel/yamux.cpp")
target_include_directories(ssho-native-tests PRIVATE
    "${PROJECT_SOURCE_DIR}/common" "${PROJECT_SOURCE_DIR}/mount" "${PROJECT_SOURCE_DIR}/tunnel")
target_link_libraries(ssho-native-tests PRIVATE ssh::ssh ssho-snappy doctest::doctest_with_main unordered_dense::unordered_dense)

if(WIN32)
    target_sources(ssho-native-tests PRIVATE
        mount_mirror_windows.cpp divert_batch_windows.cpp load_windows.cpp)
    target_compile_definitions(ssho-native-tests PRIVATE SSHO_FSP_DLL=L"$<TARGET_FILE:ssho-fsp>")
    add_dependencies(ssho-native-tests ssho-fsp)
else()
    target_sources(ssho-native-tests PRIVATE tunnel_pool_linux.cpp)
endif()

include("${doctest_SOURCE_DIR}/scripts/cmake/doctest.cmake")
doctest_discover_tests(ssho-native-tests)
