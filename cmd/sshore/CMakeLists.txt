find_program(GO go REQUIRED)
find_package(Git REQUIRED)
set(workspace "${CMAKE_BINARY_DIR}/go.work")
add_custom_command(OUTPUT go-workspace.stamp
    BYPRODUCTS "${workspace}" "${CMAKE_BINARY_DIR}/deps/x-crypto/go.mod"
    COMMAND "${CMAKE_COMMAND}" "-DGO=${GO}" "-DGIT=${GIT_EXECUTABLE}"
        "-DROOT=${PROJECT_SOURCE_DIR}" -P "${PROJECT_SOURCE_DIR}/cmake/PatchGo.cmake"
    COMMAND "${CMAKE_COMMAND}" -E touch "${CMAKE_CURRENT_BINARY_DIR}/go-workspace.stamp"
    WORKING_DIRECTORY "${CMAKE_BINARY_DIR}"
    DEPENDS "${PROJECT_SOURCE_DIR}/go.mod" "${PROJECT_SOURCE_DIR}/go.sum"
        "${PROJECT_SOURCE_DIR}/cmake/PatchGo.cmake"
        "${PROJECT_SOURCE_DIR}/cmake/patches/x-crypto-ssh.patch"
    VERBATIM)
add_custom_target(go-workspace DEPENDS go-workspace.stamp)

set(go_cmd "${CMAKE_COMMAND}" -E env "GOWORK=${workspace}" CGO_ENABLED=0 "${GO}")
set(client "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/ssho${CMAKE_EXECUTABLE_SUFFIX}")
add_custom_target(ssho ALL
    COMMAND ${go_cmd} build -o "${client}" ./cmd/sshore
    WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}"
    BYPRODUCTS "${client}" DEPENDS go-workspace VERBATIM)
install(PROGRAMS "${client}" DESTINATION . COMPONENT ssho)

if(BUILD_TESTING)
    add_test(NAME go-unit COMMAND ${go_cmd} test ./...
        WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}")
endif()

return(PROPAGATE workspace go_cmd client GIT_EXECUTABLE)
