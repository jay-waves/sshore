include(FetchContent)
FetchContent_Declare(wolfssl
    URL https://codeload.github.com/wolfSSL/wolfssl/tar.gz/refs/tags/v5.9.6-stable
    URL_HASH SHA256=e22c032dd03c637f27907b56284d5f17cd3d811ec149fe25cefc6909179a56a2
    SOURCE_SUBDIR unused)
FetchContent_Declare(wolfssh
    URL https://codeload.github.com/wolfSSL/wolfssh/tar.gz/1166a5274c070806d3407ddd14eb4f5b5fc621fb
    URL_HASH SHA256=36e023bf1d22b01f45752994c9a5925646001379c0af947aba4b51990336e897
    SOURCE_SUBDIR unused)
FetchContent_MakeAvailable(wolfssl wolfssh)

set(crypto asn coding hash hmac kdf logging memory random sha256 sha512 sha3 sp_int
    wc_port wolfmath curve25519 fe_operations wc_mlkem wc_mlkem_poly wc_mldsa
    chacha poly1305 chacha20_poly1305)
list(TRANSFORM crypto PREPEND "${wolfssl_SOURCE_DIR}/wolfcrypt/src/")
list(TRANSFORM crypto APPEND ".c")
# MSVC rejects the empty union left by disabling both RSA and ECDSA.
file(READ "${wolfssh_SOURCE_DIR}/src/ssh.c" wolf_ssh)
string(REPLACE "union wolfSSH_key {" "union wolfSSH_key { unsigned char unused;"
       wolf_ssh "${wolf_ssh}")
file(CONFIGURE OUTPUT wolf_ssh.c CONTENT "${wolf_ssh}" @ONLY)
set(wolf_sources internal log io port ossh)
list(TRANSFORM wolf_sources PREPEND "${wolfssh_SOURCE_DIR}/src/")
list(TRANSFORM wolf_sources APPEND ".c")
list(APPEND wolf_sources "${CMAKE_CURRENT_BINARY_DIR}/wolf_ssh.c")
add_library(wolf-crypto STATIC ${crypto})
if(WIN32)
    enable_language(ASM_MASM)
    set(wolf_asm asm)
else()
    enable_language(ASM)
    set(wolf_asm S)
endif()
set(wolfcrypt "${wolfssl_SOURCE_DIR}/wolfcrypt/src")
target_sources(wolf-crypto PRIVATE "${wolfcrypt}/cpuid.c"
    "${wolfcrypt}/chacha_asm.${wolf_asm}" "${wolfcrypt}/poly1305_asm.${wolf_asm}")
# Limit runtime CPU dispatch to the two SSH data-path primitives.
target_compile_definitions(wolf-crypto PUBLIC WOLFSSL_X86_64_BUILD
    USE_INTEL_CHACHA_SPEEDUP USE_INTEL_POLY1305_SPEEDUP HAVE_INTEL_AVX1= NO_AVX512_SUPPORT)
target_include_directories(wolf-crypto PUBLIC
    "${CMAKE_CURRENT_SOURCE_DIR}/common/wolf" "${wolfssl_SOURCE_DIR}" "${wolfssh_SOURCE_DIR}")
target_compile_definitions(wolf-crypto PUBLIC WOLFSSL_USER_SETTINGS)
if(WIN32)
    target_link_libraries(wolf-crypto PUBLIC ws2_32 bcrypt advapi32)
endif()

add_library(wolf-client STATIC ${wolf_sources})
target_link_libraries(wolf-client PUBLIC wolf-crypto)
target_compile_definitions(wolf-client PUBLIC NO_WOLFSSH_SERVER)
