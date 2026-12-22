add_executable(ssho-pty
    native/main.cpp
    native/routes.cpp
    native/wire.cpp)

add_executable(ssho-shell
    native/server.cpp
    native/environment.cpp
    native/wire.cpp)

target_link_libraries(ssho-pty PRIVATE ssho-transport ssho-vsock)
target_link_libraries(ssho-shell PRIVATE ssho-transport ssho-vsock)
add_dependencies(ssho-pty ssho-shell)

if(WIN32)
    include(CorePTY)
    target_compile_definitions(ssho-pty PRIVATE WIN32_LEAN_AND_MEAN NOMINMAX)
    target_compile_definitions(ssho-shell PRIVATE WIN32_LEAN_AND_MEAN NOMINMAX)
    set_property(DIRECTORY APPEND PROPERTY CMAKE_CONFIGURE_DEPENDS native/pwsh_integration.ps1)
    file(READ "${CMAKE_CURRENT_SOURCE_DIR}/native/pwsh_integration.ps1" PWSH_INTEGRATION)
    configure_file(native/pwsh.hpp.in pwsh.hpp @ONLY)

    target_include_directories(ssho-shell PRIVATE "${CMAKE_CURRENT_BINARY_DIR}")

    target_link_libraries(ssho-shell PRIVATE
        CorePTY::CorePTY
        crypt32)
    target_sources(ssho-shell PRIVATE
        native/local.cpp
        native/shell_windows.cpp
        ../common/process_windows.cpp
        ../common/process_tree_windows.cpp)
else()
    target_sources(ssho-shell PRIVATE
        native/local_posix.cpp
        ../common/process_linux.cpp
        ../common/process_tree_linux.cpp)
    target_link_libraries(ssho-shell PRIVATE llfio::llfio)
    target_link_libraries(ssho-pty PRIVATE llfio::llfio)
endif()

install(TARGETS ssho-pty ssho-shell RUNTIME DESTINATION . COMPONENT ssho)
