cmake_minimum_required(VERSION 4.3)
project(ssho_native LANGUAGES C CXX)
set(CMAKE_CXX_STANDARD 23)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_CXX_EXTENSIONS OFF)

if(CMAKE_SYSTEM_NAME STREQUAL "Linux")
    if(NOT CMAKE_SIZEOF_VOID_P EQUAL 8 OR CMAKE_SYSTEM_PROCESSOR MATCHES "ARM")
        message(FATAL_ERROR "The Linux native driver requires amd64")
    endif()
    find_package(Threads REQUIRED)
    find_library(LIBBPF_LIBRARY NAMES bpf libbpf.so.1 REQUIRED)
    include(cmake/Libssh.cmake)
    include(cmake/CppDependencies.cmake)
    set(SSHO_NATIVE_OUTPUT_DIR "${CMAKE_CURRENT_SOURCE_DIR}/../dist" CACHE PATH
        "Directory for Linux native tunnel binaries")
    add_library(ssho-native SHARED ebpf_linux.cpp ebpf_tunnel_linux.cpp)
    set_target_properties(ssho-native PROPERTIES
        PREFIX ""
        OUTPUT_NAME "ssho-native"
        LIBRARY_OUTPUT_DIRECTORY "${SSHO_NATIVE_OUTPUT_DIR}")
    target_compile_definitions(ssho-native PRIVATE
        SSHO_BPF_OBJECT_PATH="${CMAKE_CURRENT_SOURCE_DIR}/bpf/tunless_bpf.o")
    target_link_libraries(ssho-native PRIVATE Threads::Threads "${LIBBPF_LIBRARY}")
    install(TARGETS ssho-native LIBRARY DESTINATION .)
    add_executable(ssho-tunnel
        tunnel_main.cpp yamux.cpp tunnel_server.cpp tunnel_client.cpp)
    target_link_libraries(ssho-tunnel PRIVATE ssho::ssh ssho-native)
    set_target_properties(ssho-tunnel PROPERTIES
        RUNTIME_OUTPUT_DIRECTORY "${SSHO_NATIVE_OUTPUT_DIR}"
        BUILD_RPATH "$ORIGIN")
    include(cmake/Mount.cmake)
    install(TARGETS ssho-tunnel RUNTIME DESTINATION .)
    return()
endif()

if(NOT WIN32 OR NOT MSVC OR NOT CMAKE_SIZEOF_VOID_P EQUAL 8 OR CMAKE_SYSTEM_PROCESSOR MATCHES "ARM")
    message(FATAL_ERROR "The native CMake project requires Windows x64/MSVC or Linux amd64")
endif()
enable_language(RC)
set(CMAKE_MSVC_RUNTIME_LIBRARY "MultiThreaded$<$<CONFIG:Debug>:Debug>")

option(SSHO_COREPTY_ONLY "Build the CoreHost PTY DLL and probe only" OFF)
if(SSHO_COREPTY_ONLY)
    include(ExternalProject)
    ExternalProject_Add(corepty
        GIT_REPOSITORY https://github.com/yexuanxiao/corehost.git
        GIT_TAG 9a621ed6b5fb55a1be2e5ed41221c54e24f5e5eb
        GIT_SUBMODULES_RECURSE OFF
        BUILD_ALWAYS ON
        CMAKE_ARGS -DBUILD_TESTS=OFF
            -DSSHO_BUILD_PROBE=ON
            "-DCMAKE_PROJECT_CoreHost_INCLUDE=${CMAKE_CURRENT_SOURCE_DIR}/corepty.cmake"
            "-DCMAKE_BUILD_TYPE=${CMAKE_BUILD_TYPE}"
        BUILD_COMMAND "${CMAKE_COMMAND}" --build <BINARY_DIR> --config $<CONFIG> --target corepty_probe
        INSTALL_COMMAND "")
    return()
endif()

include(ExternalProject)
ExternalProject_Add(corehost_pty
    GIT_REPOSITORY https://github.com/yexuanxiao/corehost.git
    GIT_TAG 9a621ed6b5fb55a1be2e5ed41221c54e24f5e5eb
    GIT_SUBMODULES_RECURSE OFF
    BINARY_DIR "${CMAKE_CURRENT_BINARY_DIR}/corehost-pty-vs-build"
    CMAKE_GENERATOR "Visual Studio 18 2026"
    CMAKE_GENERATOR_PLATFORM x64
    BUILD_ALWAYS ON
    CMAKE_ARGS -DBUILD_TESTS=OFF
        "-DCMAKE_PROJECT_CoreHost_INCLUDE=${CMAKE_CURRENT_SOURCE_DIR}/corepty.cmake"
        "-DCMAKE_BUILD_TYPE=${CMAKE_BUILD_TYPE}"
        BUILD_COMMAND "${CMAKE_COMMAND}" --build <BINARY_DIR> --config $<CONFIG> --target ssho_corepty_bundle
    BUILD_BYPRODUCTS "<BINARY_DIR>/ssho_corepty_merged.lib"
    INSTALL_COMMAND "")

include(CTest)
include(cmake/Libssh.cmake)
include(cmake/CppDependencies.cmake)
include(cmake/WinDivert.cmake)
include(cmake/WinFsp.cmake)

add_library(ssho-native SHARED
    entry_windows.cpp driver.c divert_windows.cpp mount_windows.cpp corepty_anchor.cpp version.rc)
target_include_directories(ssho-native PRIVATE
    ${CMAKE_CURRENT_SOURCE_DIR}
    ${winfsp_headers_SOURCE_DIR}/src)
target_link_libraries(ssho-native PRIVATE advapi32 credui netapi32
    ntdll rpcrt4 secur32 shlwapi version wldap32 WinDivert)
add_dependencies(ssho-native corehost_pty)
target_link_libraries(ssho-native PRIVATE
    "${CMAKE_CURRENT_BINARY_DIR}/corehost-pty-vs-build/ssho_corepty_merged.lib"
    ntdll ole32 psapi runtimeobject user32 shell32)

# WinFsp strips the final architecture suffix from the DLL basename before
# reading its side-by-side service identifier (ssho-native.dll -> ssho.sxs).
add_custom_command(TARGET ssho-native POST_BUILD
    COMMAND "${CMAKE_COMMAND}" -E copy_if_different
        "${CMAKE_CURRENT_SOURCE_DIR}/ssho.sxs" "$<TARGET_FILE_DIR:ssho-native>")
install(TARGETS ssho-native RUNTIME DESTINATION .)
add_executable(ssho-setup setup_windows.cpp)
target_link_libraries(ssho-setup PRIVATE advapi32)
install(TARGETS ssho-setup RUNTIME DESTINATION .)

include(cmake/Tunnel.cmake)
include(cmake/Mount.cmake)
target_link_libraries(ssho-native PRIVATE WinFsp)
ssho_copy_windivert(ssho-native)
install(FILES ssho.sxs DESTINATION .)

if(BUILD_TESTING)
    add_executable(mount-mirror-test ../tests/integration/native/mount_mirror_windows.cpp)
    target_include_directories(mount-mirror-test PRIVATE "${CMAKE_CURRENT_SOURCE_DIR}")
    add_test(NAME mount-mirror COMMAND mount-mirror-test)
    add_executable(divert-batch-test divert_batch_test_windows.cpp)
    add_test(NAME divert-batch COMMAND divert-batch-test)
    add_executable(load-test load_test_windows.cpp)
    add_dependencies(load-test ssho-native)
    add_test(NAME load-native COMMAND load-test "$<TARGET_FILE:ssho-native>")
endif()
