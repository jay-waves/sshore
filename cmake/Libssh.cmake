include(FetchContent)
block()
    set(CMAKE_POLICY_DEFAULT_CMP0077 NEW)
    set(BUILD_SHARED_LIBS OFF)
    set(WITH_EXAMPLES OFF)
    if("pty" IN_LIST SSHO_COMPONENTS OR SSHO_PTY_MVP)
        set(WITH_SERVER ON)
    else()
        set(WITH_SERVER OFF)
    endif()
    set(WITH_GSSAPI OFF)
    set(WITH_ZLIB OFF)
    set(WITH_NACL OFF)
    set(WITH_PCAP OFF)
    set(WITH_SYMBOL_VERSIONING OFF)
    if(WIN32)
        # Windows does not ship OpenSSL development libraries.
        set(ENABLE_PROGRAMS OFF)
        set(ENABLE_TESTING OFF)
        set(MBEDTLS_FATAL_WARNINGS OFF)
        FetchContent_Declare(mbedtls
            URL https://github.com/Mbed-TLS/mbedtls/releases/download/mbedtls-3.6.8/mbedtls-3.6.8.tar.bz2
            URL_HASH SHA256=bc54b818e87f49c0b3281dd85d24adaede0e63b4e822e3fbd49c005a38b9595b
            EXCLUDE_FROM_ALL)
        FetchContent_MakeAvailable(mbedtls)
        target_compile_definitions(mbedcrypto PUBLIC MBEDTLS_CONFIG_FILE="ssh_crypto.h")
        # Upstream lists all PSA sources even when the API is disabled.
        get_target_property(crypto_sources mbedcrypto SOURCES)
        list(FILTER crypto_sources EXCLUDE REGEX "(^|/)psa_")
        set_property(TARGET mbedcrypto PROPERTY SOURCES "${crypto_sources}")
        target_include_directories(mbedcrypto PUBLIC "${CMAKE_CURRENT_SOURCE_DIR}/common/mbedtls")
        set(WITH_MBEDTLS ON)
        set(MBEDTLS_INCLUDE_DIR "${mbedtls_SOURCE_DIR}/include")
        set(MBEDTLS_CRYPTO_LIBRARY MbedTLS::mbedcrypto)
        set(MBEDTLS_SSL_LIBRARY MbedTLS::mbedtls)
        set(MBEDTLS_X509_LIBRARY MbedTLS::mbedx509)
    endif()
    find_package(Git REQUIRED)
    # FetchContent does not track edits to a PATCH_COMMAND input. Re-extract
    # pristine sources when the patch moves or changes instead of patching a patched tree.
    set(patch_name patches/libssh-sftp.patch)
    set(patch "${CMAKE_CURRENT_LIST_DIR}/${patch_name}")
    set(pty_patch "${CMAKE_CURRENT_LIST_DIR}/patches/libssh-pty.patch")
    set_property(DIRECTORY APPEND PROPERTY CMAKE_CONFIGURE_DEPENDS "${patch}" "${pty_patch}")
    file(SHA256 "${patch}" digest)
    file(SHA256 "${pty_patch}" pty_digest)
    string(SHA256 revision "${patch_name}:${digest}:${pty_digest}")
    string(SUBSTRING "${revision}" 0 12 revision)
    FetchContent_Declare(libssh
        SOURCE_DIR "${FETCHCONTENT_BASE_DIR}/libssh-${revision}"
        PATCH_COMMAND "${CMAKE_COMMAND}" -E env "GIT_CEILING_DIRECTORIES=${FETCHCONTENT_BASE_DIR}"
                      "${GIT_EXECUTABLE}" apply --no-index
                      "${patch}" "${pty_patch}"
        URL https://www.libssh.org/files/0.12/libssh-0.12.2.tar.xz
        URL_HASH SHA256=49560f677d96e3706a904ac2de1116e25f3680937d51e5c92198fcba4a1c1e9f
        EXCLUDE_FROM_ALL)
    if(WIN32)
        # libssh interpolates PROGRAMDATA directly into a C string in config.h.
        set(program_data "$ENV{PROGRAMDATA}")
        cmake_path(CONVERT "${program_data}" TO_CMAKE_PATH_LIST config_root)
        set(ENV{PROGRAMDATA} "${config_root}")
    endif()
    FetchContent_MakeAvailable(libssh)
    if(WIN32)
        set(ENV{PROGRAMDATA} "${program_data}")
        # libssh 0.12.2 forwards incompatible mutex callbacks to Mbed TLS.
        set_source_files_properties("${libssh_SOURCE_DIR}/src/threads/mbedtls.c"
            TARGET_DIRECTORY ssh PROPERTIES HEADER_FILE_ONLY ON)
        target_sources(ssh PRIVATE common/mbedtls/threads_windows.c)
        # Both static dependencies are private to the worker build.
        get_target_property(dependencies ssh INTERFACE_LINK_LIBRARIES)
        set_property(TARGET ssh PROPERTY INTERFACE_LINK_LIBRARIES
            "$<BUILD_LOCAL_INTERFACE:${dependencies}>")
    endif()
endblock()
