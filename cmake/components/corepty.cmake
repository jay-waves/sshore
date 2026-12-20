include(cmake/Native.cmake)
include(ExternalProject)
set_property(DIRECTORY PROPERTY EP_BASE "${FETCHCONTENT_BASE_DIR}/external")
ExternalProject_Add(corepty
    GIT_REPOSITORY https://github.com/yexuanxiao/corehost.git
    GIT_TAG 9a621ed6b5fb55a1be2e5ed41221c54e24f5e5eb
    GIT_SUBMODULES_RECURSE OFF
    CMAKE_GENERATOR "Visual Studio 18 2026"
    CMAKE_GENERATOR_PLATFORM x64
    CMAKE_ARGS -DBUILD_TESTS=OFF
        "-DCMAKE_PROJECT_CoreHost_INCLUDE=${PROJECT_SOURCE_DIR}/cmake/CoreHost.cmake"
        "-DSSHO_BIN=${CMAKE_RUNTIME_OUTPUT_DIRECTORY}"
    BUILD_ALWAYS ON
    BUILD_COMMAND "${CMAKE_COMMAND}" --build <BINARY_DIR> --config $<CONFIG> --target ssho_corepty
    BUILD_BYPRODUCTS "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/ssho-corepty.dll"
    INSTALL_COMMAND "")
install(FILES "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/ssho-corepty.dll" DESTINATION . COMPONENT ssho)

ExternalProject_Get_Property(corepty BINARY_DIR)
add_custom_target(corepty-probe
    COMMAND "${CMAKE_COMMAND}" --build "${BINARY_DIR}" --config $<CONFIG> --target corepty_probe
    DEPENDS corepty VERBATIM)

if(BUILD_TESTING)
    add_test(NAME corepty-probe COMMAND "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/corepty_probe.exe")
    set_tests_properties(corepty-probe PROPERTIES LABELS integration TIMEOUT 30)
endif()
