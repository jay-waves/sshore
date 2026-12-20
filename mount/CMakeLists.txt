add_library(ssho-mount-link STATIC mount_link.cpp)
target_link_libraries(ssho-mount-link PUBLIC ssho-transport)

include(MountDependencies)
add_library(ssho-sftp OBJECT EXCLUDE_FROM_ALL
    mount_main.cpp
    mount_sftp.cpp
    mount_watch.cpp
    snappy_frame.cpp)
target_include_directories(ssho-sftp PUBLIC .)
target_link_libraries(ssho-sftp
    PUBLIC ssho-mount-link unordered_dense::unordered_dense
    PRIVATE snappy crc32c)
add_executable(ssho-sftp-probe EXCLUDE_FROM_ALL
    ../tests/integration/native/mount_probe.cpp ../tests/integration/native/mount_watch_probe.cpp)
target_link_libraries(ssho-sftp-probe PRIVATE ssho-sftp)

add_executable(ssho-mount)
target_link_libraries(ssho-mount PRIVATE ssho-sftp)
if(WIN32)
    enable_language(RC)
    include(WinFsp)
    add_library(ssho-fsp SHARED mount_windows.cpp ../common/windows/entry_windows.cpp
        ../common/windows/driver.c ../common/windows/version.rc)
    target_include_directories(ssho-fsp PRIVATE ../common "${winfsp_headers_SOURCE_DIR}/src")
    target_link_libraries(ssho-fsp PRIVATE WinFsp advapi32 credui netapi32 ntdll rpcrt4
        secur32 shlwapi version wldap32)
    # WinFsp strips the last suffix when resolving the side-by-side service ID.
    configure_file(../common/windows/ssho.sxs "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/ssho.sxs" COPYONLY)
    install(TARGETS ssho-fsp RUNTIME DESTINATION . COMPONENT ssho)
    install(FILES ../common/windows/ssho.sxs DESTINATION . COMPONENT ssho)

    target_sources(ssho-mount PRIVATE mount_client_windows.cpp)
    target_link_libraries(ssho-mount PRIVATE ssho-fsp WinFsp advapi32 ws2_32)
else()
    find_package(PkgConfig REQUIRED)
    pkg_check_modules(FUSE REQUIRED IMPORTED_TARGET fuse3)
    target_sources(ssho-mount PRIVATE mount_linux.cpp)
    target_link_libraries(ssho-mount PRIVATE PkgConfig::FUSE)
endif()

include(Llfio)
add_executable(ssho-export mount_server.cpp export_digest.cpp export_watch.cpp)
target_include_directories(ssho-export SYSTEM PRIVATE
    "${llfio_SOURCE_DIR}/include" "${quickcpplib_SOURCE_DIR}/include" "${outcome_SOURCE_DIR}/include")
if(WIN32)
    target_sources(ssho-export PRIVATE "${ntkernel-error-category_SOURCE_DIR}/src/ntkernel_category.cpp")
    target_include_directories(ssho-export SYSTEM PRIVATE "${ntkernel-error-category_SOURCE_DIR}/include")
    target_compile_definitions(ssho-export PRIVATE
        NOMINMAX WIN32_LEAN_AND_MEAN NTKERNEL_ERROR_CATEGORY_INLINE=0)
    target_link_libraries(ssho-export PRIVATE advapi32 ntdll MbedTLS::mbedcrypto)
else()
    find_package(OpenSSL REQUIRED COMPONENTS Crypto)
    target_link_libraries(ssho-export PRIVATE Threads::Threads util OpenSSL::Crypto)
endif()
target_link_libraries(ssho-export PRIVATE ssho-mount-link)

install(TARGETS ssho-mount ssho-export RUNTIME DESTINATION . COMPONENT ssho)
add_custom_target(mount DEPENDS ssho-mount ssho-export)
