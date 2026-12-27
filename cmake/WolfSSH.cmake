include(FetchContent)
FetchContent_Declare(wolfssl
    URL https://codeload.github.com/wolfSSL/wolfssl/tar.gz/refs/tags/v5.9.6-stable
    URL_HASH SHA256=e22c032dd03c637f27907b56284d5f17cd3d811ec149fe25cefc6909179a56a2
    SOURCE_SUBDIR unused)
FetchContent_Declare(wolfssh
    URL https://codeload.github.com/wolfSSL/wolfssh/tar.gz/refs/tags/v1.6.0-stable
    URL_HASH SHA256=e345b580643af6715a4293ed7bab4e99ea562bb379adb8898eeae55c38b12f56
    SOURCE_SUBDIR unused)
FetchContent_MakeAvailable(wolfssl wolfssh)

set(crypto aes asn coding ecc hash hmac kdf logging memory random sha256 sp_int
    signature wc_encrypt wc_port wolfmath rsa curve25519 ed25519 fe_operations ge_operations sha512)
list(TRANSFORM crypto PREPEND "${wolfssl_SOURCE_DIR}/wolfcrypt/src/")
list(TRANSFORM crypto APPEND ".c")
set(wolf_sources ssh internal log io port ossh)
list(TRANSFORM wolf_sources PREPEND "${wolfssh_SOURCE_DIR}/src/")
list(TRANSFORM wolf_sources APPEND ".c")
add_library(wolf-client STATIC ${crypto} ${wolf_sources})
target_include_directories(wolf-client PUBLIC
    "${CMAKE_CURRENT_SOURCE_DIR}/common/wolf" "${wolfssl_SOURCE_DIR}" "${wolfssh_SOURCE_DIR}")
target_compile_definitions(wolf-client PUBLIC WOLFSSL_USER_SETTINGS NO_WOLFSSH_SERVER)
if(WIN32)
    target_link_libraries(wolf-client PUBLIC ws2_32 bcrypt advapi32)
endif()
