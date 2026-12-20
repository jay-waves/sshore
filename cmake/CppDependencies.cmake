include(FetchContent)
include(Outcome)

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

if(WIN32 AND ("tunnel" IN_LIST SSHO_COMPONENTS OR "pty" IN_LIST SSHO_COMPONENTS OR SSHO_PTY_MVP))
    set(WIL_BUILD_TESTS OFF CACHE BOOL "" FORCE)
    set(WIL_BUILD_PACKAGING OFF CACHE BOOL "" FORCE)
    FetchContent_Declare(wil
        GIT_REPOSITORY https://github.com/microsoft/wil.git
        GIT_TAG v1.0.260126.7
        GIT_SHALLOW TRUE)
    FetchContent_MakeAvailable(wil)
endif()
