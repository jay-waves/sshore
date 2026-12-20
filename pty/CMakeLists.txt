project(ssho-pty LANGUAGES CXX)
include(ExternalProject)
ExternalProject_Get_Property(corepty BINARY_DIR)
add_executable(ssho-pty main.cpp local.cpp)
add_dependencies(ssho-pty corepty)
target_include_directories(ssho-pty PRIVATE ../corepty)
target_link_libraries(ssho-pty PRIVATE ssho-transport ws2_32
    "${BINARY_DIR}/${CMAKE_BUILD_TYPE}/ssho-corepty.lib")
