include(FetchContent)

set(CXXOPTS_BUILD_EXAMPLES OFF CACHE BOOL "" FORCE)
set(SPDLOG_BUILD_SHARED OFF CACHE BOOL "" FORCE)
set(SPDLOG_BUILD_TESTS OFF CACHE BOOL "" FORCE)
set(SPDLOG_BUILD_EXAMPLE OFF CACHE BOOL "" FORCE)
set(BOOST_CAPY_BUILD_TESTS OFF CACHE BOOL "" FORCE)
set(BOOST_COROSIO_BUILD_TESTS OFF CACHE BOOL "" FORCE)

FetchContent_Declare(capy
    GIT_REPOSITORY https://github.com/cppalliance/capy.git
    GIT_TAG develop
    GIT_SHALLOW TRUE)
FetchContent_Declare(corosio
    GIT_REPOSITORY https://github.com/cppalliance/corosio.git
    GIT_TAG develop
    GIT_SHALLOW TRUE)

FetchContent_Declare(cxxopts
    URL https://github.com/jarro2783/cxxopts/archive/refs/heads/master.zip
    DOWNLOAD_EXTRACT_TIMESTAMP TRUE)
FetchContent_Declare(spdlog
    URL https://github.com/gabime/spdlog/archive/refs/heads/v1.x.zip
    DOWNLOAD_EXTRACT_TIMESTAMP TRUE)
FetchContent_MakeAvailable(capy corosio cxxopts spdlog)

option(SSHO_TRACY "Enable on-demand Tracy profiling of native workers" OFF)
if(SSHO_TRACY)
    set(TRACY_ENABLE ON)
    set(TRACY_ON_DEMAND ON)
    set(TRACY_ONLY_LOCALHOST ON)
    set(TRACY_NO_BROADCAST ON)
    set(TRACY_NO_CODE_TRANSFER ON)
    set(TRACY_NO_CALLSTACK ON)
    set(TRACY_NO_SAMPLING ON)
    set(TRACY_NO_SYSTEM_TRACING ON)
    set(TRACY_NO_CRASH_HANDLER ON)
    FetchContent_Declare(tracy
        URL https://codeload.github.com/wolfpld/tracy/tar.gz/refs/tags/v0.15.1
        URL_HASH SHA256=a76f40ad734dcbf1f0fcb9b010b20be7aa61799ccd1f0cfd9204d741055625a4
        EXCLUDE_FROM_ALL)
    FetchContent_MakeAvailable(tracy)
endif()

if(WIN32)
    set(WIL_BUILD_TESTS OFF CACHE BOOL "" FORCE)
    set(WIL_BUILD_PACKAGING OFF CACHE BOOL "" FORCE)
    FetchContent_Declare(wil
        GIT_REPOSITORY https://github.com/microsoft/wil.git
        GIT_TAG v1.0.260126.7
        GIT_SHALLOW TRUE)
    FetchContent_MakeAvailable(wil)
endif()
