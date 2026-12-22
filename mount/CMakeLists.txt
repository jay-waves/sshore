include(MountDependencies)

# The client and probe use the same SFTP implementation with different serve_mount entry points.
add_library(ssho-sftp OBJECT 
    mount_main.cpp 
    mount_sftp.cpp 
    mount_watch.cpp
    mount_link.cpp 
    snappy_frame.cpp)
target_include_directories(ssho-sftp PUBLIC .)
target_link_libraries(ssho-sftp PUBLIC 
    ssho-transport 
    unordered_dense::unordered_dense
    PRIVATE 
    snappy 
    crc32c)

add_executable(ssho-mount)
target_link_libraries(ssho-mount PRIVATE ssho-sftp)
if(WIN32)
    include(WinFsp)
    target_sources(ssho-mount PRIVATE 
        mount_windows.cpp 
        mount_client_windows.cpp)
    target_link_libraries(ssho-mount PRIVATE 
        WinFsp 
        advapi32 
        ws2_32)
else()
    find_package(PkgConfig REQUIRED)
    pkg_check_modules(FUSE REQUIRED IMPORTED_TARGET fuse3)
    target_sources(ssho-mount PRIVATE mount_linux.cpp)
    target_link_libraries(ssho-mount PRIVATE PkgConfig::FUSE)
endif()

# The export server has one platform adapter. Keep platform selection and
# dependencies together, then declare the target once below.
if(WIN32)
    set(export_platform_source export_windows.cpp)
    set(export_platform_libraries
        advapi32
        WIL::WIL
        MbedTLS::mbedcrypto)
    set(export_compile_definitions NOMINMAX WIN32_LEAN_AND_MEAN)
else()
    find_package(OpenSSL REQUIRED COMPONENTS Crypto)
    set(export_platform_source export_unix.cpp)
    set(export_platform_libraries
        Threads::Threads
        util
        OpenSSL::Crypto)
endif()

add_executable(ssho-export
    mount_server.cpp
    mount_link.cpp
    snappy_frame.cpp
    ${export_platform_source})
target_link_libraries(ssho-export PRIVATE
    ssho-transport
    snappy
    crc32c
    llfio::llfio
    ${export_platform_libraries})
if(export_compile_definitions)
    target_compile_definitions(ssho-export PRIVATE ${export_compile_definitions})
endif()

install(TARGETS ssho-mount ssho-export RUNTIME DESTINATION . COMPONENT ssho)
