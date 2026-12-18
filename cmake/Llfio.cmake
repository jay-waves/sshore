# LLFIO v2 header-only build. Pin the submodules instead of running upstream's
# configure-time Git bootstrap in the source tree.
include(FetchContent)
function(ssho_llfio_headers name revision digest)
    FetchContent_Declare(${name}
        URL "https://codeload.github.com/ned14/${name}/tar.gz/${revision}"
        URL_HASH SHA256=${digest}
        SOURCE_SUBDIR headers-only)
    FetchContent_MakeAvailable(${name})
    set(${name}_SOURCE_DIR "${${name}_SOURCE_DIR}" PARENT_SCOPE)
endfunction()

ssho_llfio_headers(llfio 61a9728319027eca931bc323ab446966f9a08140
    38233d937e73c6d372f8cda601d7cc66038983c5f8b02e5ae035333f27d5eba0)
ssho_llfio_headers(quickcpplib 11190d4ee2d8c1f13fe4a60cfbfb9350e121b4ec
    769715373d3043365ee0705b0fa5f7293b58da13355418df265a679f79a9c066)
ssho_llfio_headers(outcome 3449c008e53393da9bf7ac58987aa1e6cfb21a57
    49bec50be48aa7764d5db2659203270f3a53422801659336c9e5d358c56cb3dc)
ssho_llfio_headers(wg14_signals 72106c578aec2298131cbefb4ac4a29292a765ef
    8698b94a1caddab4f55e8a4a6ffb3df5e94010e4ea04dc69712930a54666d320)
ssho_llfio_headers(ntkernel-error-category bb4cc52da2a2f9db176de188a9d44ec254b7dc5c
    36266fba75d331f9db358cd9e004dadfefd4c0c1d68d8ec1773289b24c7ecacf)

# LLFIO includes wg14_signals by relative path.
file(COPY "${wg14_signals_SOURCE_DIR}/include" DESTINATION "${llfio_SOURCE_DIR}/include/llfio/wg14_signals")
add_executable(ssho-export mount/mount_server.cpp mount/export_digest.cpp mount/export_watch.cpp)
target_include_directories(ssho-export PRIVATE common)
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
# Use libssh's SFTP v3 constants without linking a second SSH transport.
target_include_directories(ssho-export SYSTEM PRIVATE "$<TARGET_PROPERTY:ssh,INTERFACE_INCLUDE_DIRECTORIES>")
