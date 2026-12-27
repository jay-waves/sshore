include(MountDependencies)

if(WIN32)
    set(mount_platform windows)
    set(mount_io windows)
else()
    set(mount_platform linux)
    set(mount_io posix)
endif()

# The probe supplies its own serve_mount entry point.
add_library(ssho-sftp STATIC
    mount_main.cpp mount_sftp.cpp mount_transfer.cpp mount_watch.cpp mount_link.cpp
    ${mount_io}/mount_io.cpp snappy_frame.cpp)
target_include_directories(ssho-sftp PUBLIC . PRIVATE ${mount_io})
target_link_libraries(ssho-sftp PUBLIC ssho-transport unordered_dense::unordered_dense
    PRIVATE snappy crc32c)

add_executable(ssho-mount main.cpp ${mount_platform}/client.cpp)
target_include_directories(ssho-mount PRIVATE ${mount_io})
target_link_libraries(ssho-mount PRIVATE ssho-sftp)

add_executable(ssho-export
    mount_server.cpp mount_link.cpp snappy_frame.cpp
    ${mount_io}/mount_io.cpp
    ${mount_platform}/export.cpp
    ${mount_platform}/export_fs.cpp)
target_include_directories(ssho-export PRIVATE .)
target_link_libraries(ssho-export PRIVATE ssho-transport snappy crc32c llfio::llfio)

if(WIN32)
    include(WinFsp)
    foreach(target ssho-sftp ssho-export)
        target_compile_definitions(${target} PRIVATE NOMINMAX WIN32_LEAN_AND_MEAN)
    endforeach()
    target_compile_definitions(ssho-mount PRIVATE NOMINMAX)
    target_sources(ssho-mount PRIVATE windows/winfsp_bridge.cpp)
    # Select the runtime matching the active driver before the first WinFsp call.
    target_link_options(ssho-mount PRIVATE /DELAYLOAD:winfsp-x64.dll)
    target_link_libraries(ssho-mount PRIVATE WinFsp delayimp WIL::WIL advapi32 ws2_32)
    target_link_libraries(ssho-export PRIVATE advapi32 WIL::WIL MbedTLS::mbedcrypto)
else()
    find_package(PkgConfig REQUIRED)
    pkg_check_modules(FUSE REQUIRED IMPORTED_TARGET fuse3)
    find_package(OpenSSL REQUIRED COMPONENTS Crypto)
    target_link_libraries(ssho-mount PRIVATE PkgConfig::FUSE)
    target_link_libraries(ssho-export PRIVATE Threads::Threads util OpenSSL::Crypto)
endif()

install(TARGETS ssho-mount ssho-export RUNTIME DESTINATION . COMPONENT ssho)
