# Included by CoreHost after its PTY libraries.
set(CMAKE_RUNTIME_OUTPUT_DIRECTORY "${SSHO_BIN}")
add_library(ssho-corepty SHARED corepty_windows.cpp)
target_link_libraries(ssho-corepty PRIVATE libcorepty conpty_static advapi32)

add_executable(corepty_probe EXCLUDE_FROM_ALL corepty_probe.cpp)
target_link_libraries(corepty_probe PRIVATE ssho-corepty)
