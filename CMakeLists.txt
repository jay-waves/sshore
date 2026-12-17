cmake_minimum_required(VERSION 4.3)
project(ssho_native LANGUAGES C CXX)
set(CMAKE_CXX_STANDARD 23)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_CXX_EXTENSIONS OFF)

set(FETCHCONTENT_BASE_DIR "${CMAKE_BINARY_DIR}/deps" CACHE PATH "Native dependencies")
set(CMAKE_RUNTIME_OUTPUT_DIRECTORY "${CMAKE_BINARY_DIR}/bin")
set(CMAKE_LIBRARY_OUTPUT_DIRECTORY "${CMAKE_BINARY_DIR}/bin")
set(CMAKE_ARCHIVE_OUTPUT_DIRECTORY "${CMAKE_BINARY_DIR}/lib")
set_property(DIRECTORY PROPERTY EP_BASE "${FETCHCONTENT_BASE_DIR}/external")

if(CMAKE_SYSTEM_NAME STREQUAL "Linux")
    if(NOT CMAKE_SIZEOF_VOID_P EQUAL 8 OR CMAKE_SYSTEM_PROCESSOR MATCHES "ARM")
        message(FATAL_ERROR "The Linux native driver requires amd64")
    endif()
    find_package(Threads REQUIRED)
    find_library(LIBBPF_LIBRARY NAMES bpf libbpf.so.1 REQUIRED)
    include(cmake/Libssh.cmake)
    include(cmake/CppDependencies.cmake)
    add_library(ssho-native SHARED tunnel/ebpf_linux.cpp tunnel/ebpf_tunnel_linux.cpp)
    target_include_directories(ssho-native PRIVATE common)
    set_target_properties(ssho-native PROPERTIES PREFIX "")
    target_compile_definitions(ssho-native PRIVATE
        SSHO_BPF_OBJECT_PATH="${CMAKE_CURRENT_SOURCE_DIR}/tunnel/bpf/tunless_bpf.o")
    target_link_libraries(ssho-native PRIVATE Threads::Threads "${LIBBPF_LIBRARY}")
    install(TARGETS ssho-native LIBRARY DESTINATION . COMPONENT ssho)
    add_executable(ssho-tunnel
        tunnel/tunnel_main.cpp tunnel/yamux.cpp
        tunnel/tunnel_server.cpp tunnel/tunnel_client.cpp)
    target_include_directories(ssho-tunnel PRIVATE common)
    target_link_libraries(ssho-tunnel PRIVATE ssho::ssh ssho-native)
    set_target_properties(ssho-tunnel PROPERTIES BUILD_RPATH "$ORIGIN" INSTALL_RPATH "$ORIGIN")
    include(cmake/Mount.cmake)
    install(TARGETS ssho-tunnel RUNTIME DESTINATION . COMPONENT ssho)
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
            "-DCMAKE_PROJECT_CoreHost_INCLUDE=${CMAKE_CURRENT_SOURCE_DIR}/corepty/corepty.cmake"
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
    CMAKE_GENERATOR "Visual Studio 18 2026"
    CMAKE_GENERATOR_PLATFORM x64
    BUILD_ALWAYS ON
    CMAKE_ARGS -DBUILD_TESTS=OFF
        "-DCMAKE_PROJECT_CoreHost_INCLUDE=${CMAKE_CURRENT_SOURCE_DIR}/corepty/corepty.cmake"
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
    common/windows/entry_windows.cpp common/windows/driver.c tunnel/divert_windows.cpp
    mount/mount_windows.cpp corepty/corepty_anchor.cpp common/windows/version.rc)
target_include_directories(ssho-native PRIVATE
    common
    ${winfsp_headers_SOURCE_DIR}/src)
target_link_libraries(ssho-native PRIVATE advapi32 credui netapi32
    ntdll rpcrt4 secur32 shlwapi version wldap32 WinDivert)
add_dependencies(ssho-native corehost_pty)
ExternalProject_Get_Property(corehost_pty BINARY_DIR)
target_link_libraries(ssho-native PRIVATE
    "${BINARY_DIR}/ssho_corepty_merged.lib"
    ntdll ole32 psapi runtimeobject user32 shell32)

# WinFsp strips the final architecture suffix from the DLL basename before
# reading its side-by-side service identifier (ssho-native.dll -> ssho.sxs).
add_custom_command(TARGET ssho-native POST_BUILD
    COMMAND "${CMAKE_COMMAND}" -E copy_if_different
        "${CMAKE_CURRENT_SOURCE_DIR}/common/windows/ssho.sxs" "$<TARGET_FILE_DIR:ssho-native>")
install(TARGETS ssho-native RUNTIME DESTINATION . COMPONENT ssho)
add_executable(ssho-setup common/windows/setup_windows.cpp)
target_link_libraries(ssho-setup PRIVATE advapi32)
install(TARGETS ssho-setup RUNTIME DESTINATION . COMPONENT ssho)

include(cmake/Tunnel.cmake)
include(cmake/Mount.cmake)
target_link_libraries(ssho-native PRIVATE WinFsp)
ssho_copy_windivert(ssho-native)
install(FILES common/windows/ssho.sxs DESTINATION . COMPONENT ssho)

if(BUILD_TESTING)
    add_executable(mount-mirror-test tests/integration/native/mount_mirror_windows.cpp)
    target_include_directories(mount-mirror-test PRIVATE mount)
    add_test(NAME mount-mirror COMMAND mount-mirror-test)
    add_executable(divert-batch-test tunnel/divert_batch_test_windows.cpp)
    add_test(NAME divert-batch COMMAND divert-batch-test)
    add_executable(load-test common/windows/load_test_windows.cpp)
    add_dependencies(load-test ssho-native)
    add_test(NAME load-native COMMAND load-test "$<TARGET_FILE:ssho-native>")
endif()
