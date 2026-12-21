add_custom_target(runtime DEPENDS ssho ssho-pty ssho-mount ssho-export ssho-capture ssho-forward)
if(WIN32)
    add_executable(ssho-setup ../common/windows/setup_windows.cpp)
    target_link_libraries(ssho-setup PRIVATE advapi32)
    install(TARGETS ssho-setup RUNTIME DESTINATION . COMPONENT ssho)
    add_dependencies(runtime ssho-setup)
endif()

add_custom_target(installers
    COMMAND "${CMAKE_COMMAND}" --install "${CMAKE_BINARY_DIR}" --component ssho
        --prefix "${PROJECT_SOURCE_DIR}/dist"
    COMMAND "${CMAKE_COMMAND}" "-DGO=${GO}" "-DGIT=${GIT_EXECUTABLE}" "-DWORKSPACE=${workspace}"
        -P "${CMAKE_CURRENT_LIST_DIR}/Package.cmake"
    DEPENDS runtime WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}" VERBATIM)
