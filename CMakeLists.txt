cmake_minimum_required(VERSION 4.3)
project(ssho LANGUAGES NONE)

list(APPEND CMAKE_MODULE_PATH "${PROJECT_SOURCE_DIR}/cmake")
set(CMAKE_RUNTIME_OUTPUT_DIRECTORY "${CMAKE_BINARY_DIR}/bin")
set(CMAKE_LIBRARY_OUTPUT_DIRECTORY "${CMAKE_BINARY_DIR}/bin")
set(CMAKE_ARCHIVE_OUTPUT_DIRECTORY "${CMAKE_BINARY_DIR}/lib")

option(BUILD_TESTING "Enable tests" ON)
if(BUILD_TESTING)
    enable_testing()
endif()

option(SSHO_GO_ONLY "Build the Go CLI, daemon and PTY without native workers" OFF)

find_program(GO go REQUIRED)
set(go_cmd "${CMAKE_COMMAND}" -E env CGO_ENABLED=0 "${GO}")
set(client "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/ssho${CMAKE_EXECUTABLE_SUFFIX}")
add_custom_target(ssho ALL
    COMMAND ${go_cmd} build -o "${client}" ./cmd/ssho
    WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}"
    BYPRODUCTS "${client}"
    VERBATIM)
install(PROGRAMS "${client}" DESTINATION . COMPONENT ssho)

if(BUILD_TESTING)
    add_test(NAME go-unit
        COMMAND ${go_cmd} test ./...
        WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}")
endif()

set(pty_worker "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/ssho-pty${CMAKE_EXECUTABLE_SUFFIX}")
add_custom_target(ssho-pty ALL
    COMMAND ${go_cmd} build -o "${pty_worker}" ./cmd/ssho-pty
    WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}"
    BYPRODUCTS "${pty_worker}"
    VERBATIM)
install(PROGRAMS "${pty_worker}" DESTINATION . COMPONENT ssho)

add_dependencies(ssho ssho-pty)

if(SSHO_GO_ONLY OR APPLE)
    return()
endif()

set(CMAKE_CXX_STANDARD 23)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_CXX_EXTENSIONS OFF)
enable_language(C CXX)
if(WIN32)
    if(NOT MSVC)
        message(FATAL_ERROR "Windows workers require MSVC")
    endif()
    set(CMAKE_MSVC_RUNTIME_LIBRARY "MultiThreaded$<$<CONFIG:Debug>:Debug>")
elseif(UNIX AND LINUX)
    find_package(Threads REQUIRED)
else()
    message(FATAL_ERROR "No native workers for ${CMAKE_SYSTEM_NAME}. Use the ssho preset.")
endif()
if(NOT CMAKE_SIZEOF_VOID_P EQUAL 8 OR NOT CMAKE_SYSTEM_PROCESSOR MATCHES "^(AMD64|amd64|x86_64|X86_64)$")
    message(FATAL_ERROR "Native workers require x64")
endif()

# Keep the toolchain's debug info, runtime and assertion settings.
foreach(lang C CXX)
    set(dev_flags CMAKE_${lang}_FLAGS_RELWITHDEBINFO)
    set(release_flags CMAKE_${lang}_FLAGS_RELEASE)
    if(MSVC)
        string(REPLACE "/O2" "/O1" ${dev_flags} "${${dev_flags}}")
    else()
        string(REPLACE "-O2" "-O1" ${dev_flags} "${${dev_flags}}")
        string(REPLACE "-O3" "-O2" ${release_flags} "${${release_flags}}")
    endif()
endforeach()

set(FETCHCONTENT_BASE_DIR "${CMAKE_BINARY_DIR}/deps" CACHE PATH "Dependencies")
include(WolfSSH)
include(CppDependencies)

# Project sources use headers only. Avoid a module scan for every C++ source.
set(CMAKE_CXX_SCAN_FOR_MODULES OFF)
add_subdirectory(common)
add_subdirectory(mount)
add_subdirectory(tunnel)
add_subdirectory(packaging)
if(BUILD_TESTING)
    add_subdirectory(tests)
endif()
