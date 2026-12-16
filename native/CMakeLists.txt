cmake_minimum_required(VERSION 4.3)
project(ssho_native LANGUAGES C CXX RC)
if(NOT WIN32 OR NOT MSVC OR NOT CMAKE_SIZEOF_VOID_P EQUAL 8 OR CMAKE_SYSTEM_PROCESSOR MATCHES "ARM")
    message(FATAL_ERROR "The native CMake project requires Windows x64 and MSVC")
endif()
set(CMAKE_CXX_STANDARD 23)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_CXX_EXTENSIONS OFF)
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
    INSTALL_COMMAND "")

include(FetchContent)
FetchContent_Declare(winfsp
    URL https://codeload.github.com/winfsp/winfsp/zip/refs/tags/v2.2
    URL_HASH SHA256=eded5e0ca5c615ed1e3a8cb7fe91257ae9f7525068e786ad152d02558e5d7bb5)
FetchContent_Declare(windivert
    URL https://codeload.github.com/basil00/WinDivert/zip/refs/tags/v2.2.2
    URL_HASH SHA256=65ec79c9e6afa99f648a3f4d1f6db794640b40d0b65bd438770ea503ee14ecb7)
FetchContent_MakeAvailable(winfsp windivert)

set(fsp ${winfsp_SOURCE_DIR}/src)
set(wd ${windivert_SOURCE_DIR}/dll)
# Only the ssho ABI is public. Compile the WinFsp disk API privately and
# omit the FUSE compatibility libraries and their thread cleanup hooks.
set(private_inc "${CMAKE_CURRENT_BINARY_DIR}/include")
file(READ "${winfsp_SOURCE_DIR}/inc/winfsp/winfsp.h" header)
string(REPLACE "__declspec(dllexport)" "" header "${header}")
file(WRITE "${private_inc}/winfsp/winfsp.h" "${header}")
file(READ "${fsp}/dll/library.c" library)
string(REPLACE "fsp_fuse_finalize(Dynamic);" "" library "${library}")
string(REPLACE "fsp_fuse_finalize_thread();" "" library "${library}")
file(WRITE "${CMAKE_CURRENT_BINARY_DIR}/library.c" "${library}")
file(GLOB fsp_sources "${fsp}/dll/*.c")
list(REMOVE_ITEM fsp_sources "${fsp}/dll/library.c" "${fsp}/dll/sxs.c")
list(APPEND fsp_sources driver.c)
list(APPEND fsp_sources "${CMAKE_CURRENT_BINARY_DIR}/library.c")
add_library(fsp_objects OBJECT ${fsp_sources}
    ${fsp}/shared/ku/mountmgr.c ${fsp}/shared/ku/posix.c
    ${fsp}/dll/eventlog/eventlog.rc)
target_include_directories(fsp_objects PRIVATE
    ${private_inc}
    ${fsp} ${winfsp_SOURCE_DIR}/inc ${fsp}/dll/eventlog)
target_compile_definitions(fsp_objects PRIVATE
    UNICODE _UNICODE WINFSPDLL_EXPORTS _WIN32_WINNT=0x0601 NTDDI_VERSION=0x06010000
    MyProductName=WinFsp MyProductFileName=winfsp
    MyFsctlRegisterPath="." MyEventLogRegisterPath="." MyNpRegisterPath=".")

# Keep the driver's device class identifiers in sync with the pinned source.
file(READ "${winfsp_SOURCE_DIR}/build/VStudio/build.version.props" props)
foreach(key MyFspFsctlDeviceClassGuid MyFspFsvrtDeviceClassGuid)
    string(REGEX MATCH "<${key}>([^<]+)</${key}>" match "${props}")
    target_compile_definitions(fsp_objects PRIVATE "${key}=${CMAKE_MATCH_1}")
endforeach()

# The combined DLL uses the MSVC CRT startup and forwards loader notifications.
set_source_files_properties(${CMAKE_CURRENT_BINARY_DIR}/library.c PROPERTIES COMPILE_DEFINITIONS
    "DllMain=FspDllMain;_DllMainCRTStartup=FspUnusedStartup")

# Omit WinDivert's standalone CRT replacements from the build copy.
file(READ "${wd}/windivert.c" source)
string(FIND "${source}" "#pragma intrinsic(memcpy)" begin)
string(FIND "${source}" "#define WINDIVERT_INLINE" end)
string(SUBSTRING "${source}" 0 ${begin} prefix)
string(SUBSTRING "${source}" ${end} -1 suffix)
file(WRITE "${CMAKE_CURRENT_BINARY_DIR}/divert.c" "${prefix}${suffix}")

add_library(ssho-native SHARED
    entry_windows.cpp divert_windows.cpp mount_windows.cpp corepty_anchor.cpp version.rc
    ${CMAKE_CURRENT_BINARY_DIR}/divert.c)
target_include_directories(ssho-native PRIVATE ${CMAKE_CURRENT_SOURCE_DIR} ${private_inc} ${winfsp_SOURCE_DIR}/inc ${wd} ${windivert_SOURCE_DIR}/include)
target_link_libraries(ssho-native PRIVATE fsp_objects advapi32 credui netapi32
    ntdll rpcrt4 secur32 shlwapi version wldap32)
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
install(FILES ssho.sxs DESTINATION .)
install(SCRIPT drivers.cmake)

include(CTest)
if(BUILD_TESTING)
    add_executable(divert-batch-test divert_batch_test_windows.cpp)
    add_test(NAME divert-batch COMMAND divert-batch-test)
    add_executable(load-test load_test_windows.cpp)
    add_dependencies(load-test ssho-native)
    add_test(NAME load-native COMMAND load-test "$<TARGET_FILE:ssho-native>")
endif()
