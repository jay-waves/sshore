add_library(ssho-mount-link STATIC mount/mount_link.cpp)
target_link_libraries(ssho-mount-link PUBLIC ssho-transport)
include(cmake/Llfio.cmake)
include(cmake/MountDependencies.cmake)
add_library(ssho-sftp OBJECT EXCLUDE_FROM_ALL
    mount/mount_main.cpp
    mount/mount_sftp.cpp
    mount/mount_watch.cpp
    mount/snappy_frame.cpp)
target_include_directories(ssho-sftp PUBLIC mount common)
target_link_libraries(ssho-sftp
    PUBLIC ssho-mount-link unordered_dense::unordered_dense
    PRIVATE snappy crc32c)
add_executable(ssho-sftp-probe EXCLUDE_FROM_ALL
    tests/integration/native/mount_probe.cpp tests/integration/native/mount_watch_probe.cpp)
target_link_libraries(ssho-sftp-probe PRIVATE ssho-sftp)

add_executable(ssho-mount)
target_link_libraries(ssho-mount PRIVATE ssho-sftp)
install(TARGETS ssho-mount ssho-export RUNTIME DESTINATION . COMPONENT ssho)
if(WIN32)
    target_sources(ssho-mount PRIVATE mount/mount_client_windows.cpp)
    target_link_libraries(ssho-mount PRIVATE ssho-native WinFsp advapi32 ws2_32)
else()
    find_package(PkgConfig REQUIRED)
    pkg_check_modules(FUSE REQUIRED IMPORTED_TARGET fuse3)
    target_sources(ssho-mount PRIVATE mount/mount_linux.cpp)
    target_link_libraries(ssho-mount PRIVATE PkgConfig::FUSE)
endif()
