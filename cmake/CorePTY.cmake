include(ExternalProject)

set(patch "${CMAKE_CURRENT_LIST_DIR}/patches/corehost.patch")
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
        -P "${CMAKE_CURRENT_LIST_DIR}/ApplyPatch.cmake"
    CMAKE_ARGS "-DCMAKE_BUILD_TYPE=${CMAKE_BUILD_TYPE}"
        "-DCMAKE_CXX_STANDARD=${CMAKE_CXX_STANDARD}"
        "-DCMAKE_CXX_STANDARD_REQUIRED=${CMAKE_CXX_STANDARD_REQUIRED}"
        "-DCMAKE_CXX_EXTENSIONS=${CMAKE_CXX_EXTENSIONS}"
        "-DSSHO_COREPTY_DIR=${CMAKE_CURRENT_SOURCE_DIR}/corepty"
        "-DSSHO_BIN=${CMAKE_RUNTIME_OUTPUT_DIRECTORY}"
    BUILD_ALWAYS ON
    BUILD_COMMAND "${CMAKE_COMMAND}" --build <BINARY_DIR> --target ssho-corepty
    BUILD_BYPRODUCTS "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/ssho-corepty.dll"
        "<BINARY_DIR>/${CMAKE_BUILD_TYPE}/ssho-corepty.lib"
    INSTALL_COMMAND "")
install(FILES "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/ssho-corepty.dll" DESTINATION . COMPONENT ssho)

ExternalProject_Get_Property(corepty BINARY_DIR)
add_library(CorePTY::CorePTY SHARED IMPORTED)
set_target_properties(CorePTY::CorePTY PROPERTIES
    IMPORTED_LOCATION "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/ssho-corepty.dll"
    IMPORTED_IMPLIB "${BINARY_DIR}/${CMAKE_BUILD_TYPE}/ssho-corepty.lib"
    INTERFACE_INCLUDE_DIRECTORIES "${CMAKE_CURRENT_SOURCE_DIR}/corepty")
add_dependencies(CorePTY::CorePTY corepty)

if(BUILD_TESTING)
    add_custom_target(corepty-probe
        COMMAND "${CMAKE_COMMAND}" --build "${BINARY_DIR}" --target corepty_probe
        DEPENDS corepty VERBATIM)
    add_test(NAME corepty-probe COMMAND "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/corepty_probe.exe")
    set_tests_properties(corepty-probe PROPERTIES LABELS integration TIMEOUT 30)
endif()
