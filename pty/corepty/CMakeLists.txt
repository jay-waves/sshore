# Included by the pinned CoreHost project after its PTY libraries.
if(PROJECT_NAME STREQUAL "CoreHost")
    set(CMAKE_RUNTIME_OUTPUT_DIRECTORY "${SSHO_BIN}")
    add_library(ssho-corepty SHARED corepty_windows.cpp)
    target_link_libraries(ssho-corepty PRIVATE libcorepty conpty_static advapi32)

    add_executable(corepty_probe EXCLUDE_FROM_ALL corepty_probe.cpp)
    target_link_libraries(corepty_probe PRIVATE ssho-corepty)
    return()
endif()

include(ExternalProject)
find_package(Git REQUIRED)

set(patch "${PROJECT_SOURCE_DIR}/cmake/patches/corehost.patch")
set_property(DIRECTORY APPEND PROPERTY CMAKE_CONFIGURE_DEPENDS "${patch}")
file(SHA256 "${patch}" revision)
string(SUBSTRING "${revision}" 0 12 revision)

ExternalProject_Add(corepty
    PREFIX "${FETCHCONTENT_BASE_DIR}/corehost-${revision}"
    GIT_REPOSITORY https://github.com/yexuanxiao/corehost.git
    GIT_TAG 9a621ed6b5fb55a1be2e5ed41221c54e24f5e5eb
    GIT_SUBMODULES_RECURSE OFF
    GIT_CONFIG core.autocrlf=false
    UPDATE_COMMAND ""
    PATCH_COMMAND "${CMAKE_COMMAND}" "-DGIT=${GIT_EXECUTABLE}" "-DPATCH=${patch}"
        -P "${PROJECT_SOURCE_DIR}/cmake/ApplyPatch.cmake"
    CMAKE_ARGS "-DCMAKE_BUILD_TYPE=${CMAKE_BUILD_TYPE}"
        "-DSSHO_COREPTY_DIR=${CMAKE_CURRENT_SOURCE_DIR}"
        "-DSSHO_BIN=${CMAKE_RUNTIME_OUTPUT_DIRECTORY}"
    BUILD_ALWAYS ON
    BUILD_COMMAND "${CMAKE_COMMAND}" --build <BINARY_DIR> --target ssho-corepty
    BUILD_BYPRODUCTS "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/ssho-corepty.dll"
        "<BINARY_DIR>/${CMAKE_BUILD_TYPE}/ssho-corepty.lib"
    INSTALL_COMMAND "")
install(FILES "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/ssho-corepty.dll" DESTINATION . COMPONENT ssho)

ExternalProject_Get_Property(corepty BINARY_DIR)
add_custom_target(corepty-probe
    COMMAND "${CMAKE_COMMAND}" --build "${BINARY_DIR}" --target corepty_probe
    DEPENDS corepty VERBATIM)

if(BUILD_TESTING)
    add_test(NAME corepty-probe COMMAND "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/corepty_probe.exe")
    set_tests_properties(corepty-probe PROPERTIES LABELS integration TIMEOUT 30)
endif()
