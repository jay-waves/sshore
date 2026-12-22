find_program(GO go REQUIRED)
set(go_cmd "${CMAKE_COMMAND}" -E env CGO_ENABLED=0 "${GO}")
set(client "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/ssho${CMAKE_EXECUTABLE_SUFFIX}")
add_custom_target(ssho ALL
    COMMAND ${go_cmd} build -o "${client}" ./cmd/sshore
    WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}"
    BYPRODUCTS "${client}" VERBATIM)
install(PROGRAMS "${client}" DESTINATION . COMPONENT ssho)

if(BUILD_TESTING)
    add_test(NAME go-unit COMMAND ${go_cmd} test ./...
        WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}")
endif()

return(PROPAGATE go_cmd client)
