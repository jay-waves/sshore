include(FetchContent)

block()
    # Use modern option and MSVC runtime policies in the Google subprojects.
    set(CMAKE_POLICY_VERSION_MINIMUM 3.15)
    set(BUILD_SHARED_LIBS OFF)
    set(SNAPPY_BUILD_TESTS OFF)
    set(SNAPPY_BUILD_BENCHMARKS OFF)
    set(SNAPPY_INSTALL OFF)
    set(CRC32C_BUILD_TESTS OFF)
    set(CRC32C_BUILD_BENCHMARKS OFF)
    set(CRC32C_USE_GLOG OFF)
    set(CRC32C_INSTALL OFF)

    FetchContent_Declare(unordered_dense
        URL https://codeload.github.com/martinus/unordered_dense/tar.gz/refs/tags/v4.8.1
        URL_HASH SHA256=9f7202ec6d8353932ef865d33f5872e4b7a1356e9032da7cd09c3a0c5bb2b7de
        EXCLUDE_FROM_ALL)
    FetchContent_Declare(pfr
        URL https://codeload.github.com/boostorg/pfr/tar.gz/refs/tags/boost-1.90.0
        URL_HASH SHA256=38a761989ece4dad406d9e2ea2a4ba618ba44ce517721239d532a61479aca0a1
        EXCLUDE_FROM_ALL)
    FetchContent_Declare(snappy
        URL https://codeload.github.com/google/snappy/tar.gz/refs/tags/1.2.2
        URL_HASH SHA256=90f74bc1fbf78a6c56b3c4a082a05103b3a56bb17bca1a27e052ea11723292dc
        EXCLUDE_FROM_ALL)
    FetchContent_Declare(crc32c
        URL https://codeload.github.com/google/crc32c/tar.gz/refs/tags/1.1.2
        URL_HASH SHA256=ac07840513072b7fcebda6e821068aa04889018f24e10e46181068fb214d7e56
        EXCLUDE_FROM_ALL)
    FetchContent_MakeAvailable(unordered_dense snappy crc32c)

    set(BUILD_TESTING OFF)
    FetchContent_MakeAvailable(pfr)
endblock()
