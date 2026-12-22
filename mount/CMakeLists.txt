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

add_executable(ssho-export 
    mount_server.cpp 
    mount_link.cpp 
    snappy_frame.cpp)
target_link_libraries(ssho-export PRIVATE 
    ssho-transport 
    snappy 
    crc32c 
    llfio::llfio)
if(WIN32)
    target_sources(ssho-export PRIVATE export_windows.cpp)
    target_compile_definitions(ssho-export PRIVATE NOMINMAX WIN32_LEAN_AND_MEAN)
    target_link_libraries(ssho-export PRIVATE 
        advapi32 
        WIL::WIL
        MbedTLS::mbedcrypto)
else()
    target_sources(ssho-export PRIVATE export_unix.cpp)
    find_package(OpenSSL REQUIRED COMPONENTS Crypto)
    target_link_libraries(ssho-export PRIVATE 
        Threads::Threads 
        util 
        OpenSSL::Crypto)
endif()

install(TARGETS ssho-mount ssho-export RUNTIME DESTINATION . COMPONENT ssho)
