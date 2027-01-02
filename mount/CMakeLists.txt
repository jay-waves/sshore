include(MountDependencies)

if(WIN32)
    set(mount_platform windows)
    set(mount_io windows)
else()
    set(mount_platform linux)
    set(mount_io posix)
endif()

add_library(ssho-mount-core STATIC
    mount_client.cpp mount_session.cpp mount_file.cpp mount_directory.cpp
    mount_namespace.cpp mount_attributes.cpp mount_loop.cpp ${mount_io}/mount_io.cpp snappy_frame.cpp)
target_include_directories(ssho-mount-core PUBLIC . PRIVATE ${mount_io})
target_link_libraries(ssho-mount-core PUBLIC ssho-transport
    PRIVATE Boost::pfr unordered_dense::unordered_dense snappy crc32c)

# Only the worker and probe provide serve_mount. Keep their entry point
# out of the library used by event-loop tests and benchmarks.
add_library(ssho-mount-entry STATIC mount_main.cpp)
target_link_libraries(ssho-mount-entry PUBLIC ssho-mount-core PRIVATE cxxopts::cxxopts)

add_executable(ssho-mount main.cpp ${mount_platform}/client.cpp)
target_include_directories(ssho-mount PRIVATE ${mount_io})
target_link_libraries(ssho-mount PRIVATE ssho-mount-entry)

add_executable(ssho-export
    export_main.cpp mount_server.cpp snappy_frame.cpp
    ${mount_platform}/export.cpp
    ${mount_platform}/fio.cpp
    ${mount_platform}/export_fs.cpp)
target_include_directories(ssho-export PRIVATE .)
target_link_libraries(ssho-export PRIVATE ssho-transport cxxopts::cxxopts Boost::pfr snappy crc32c wolf-client)

if(WIN32)
    include(WinFsp)
    foreach(target ssho-mount-core ssho-mount-entry ssho-export)
        target_compile_definitions(${target} PRIVATE NOMINMAX WIN32_LEAN_AND_MEAN)
    endforeach()
    target_link_libraries(ssho-mount-core PRIVATE WIL::WIL)
    target_link_libraries(ssho-mount-entry PRIVATE WIL::WIL)
    target_compile_definitions(ssho-mount PRIVATE NOMINMAX)
    target_sources(ssho-mount PRIVATE windows/winfsp_bridge.cpp)
    # Select the runtime matching the active driver before the first WinFsp call.
    target_link_options(ssho-mount PRIVATE /DELAYLOAD:winfsp-x64.dll)
    target_link_libraries(ssho-mount PRIVATE WinFsp delayimp WIL::WIL advapi32 ws2_32)
    target_link_libraries(ssho-export PRIVATE advapi32 ntdll WIL::WIL)
else()
    find_package(PkgConfig REQUIRED)
    pkg_check_modules(FUSE REQUIRED IMPORTED_TARGET fuse3)
    target_link_libraries(ssho-mount PRIVATE PkgConfig::FUSE)
    target_link_libraries(ssho-export PRIVATE Threads::Threads util)
endif()

install(TARGETS ssho-mount ssho-export RUNTIME DESTINATION . COMPONENT ssho)
