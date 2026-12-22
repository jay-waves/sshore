add_executable(ssho-pty
    main.cpp
    routes.cpp
    wire.cpp)

add_executable(ssho-shell
    server.cpp
    environment.cpp
    wire.cpp)

target_link_libraries(ssho-pty PRIVATE ssho-transport ssho-vsock)
target_link_libraries(ssho-shell PRIVATE ssho-transport ssho-vsock)
add_dependencies(ssho-pty ssho-shell)

target_include_directories(ssho-pty PRIVATE "${CMAKE_CURRENT_SOURCE_DIR}")
target_include_directories(ssho-shell PRIVATE "${CMAKE_CURRENT_SOURCE_DIR}")

if(WIN32)
    target_sources(ssho-pty PRIVATE windows/worker.cpp windows/client_io.cpp windows/account_wsl.cpp)
    include(CorePTY)
    target_compile_definitions(ssho-pty PRIVATE WIN32_LEAN_AND_MEAN NOMINMAX)
    target_compile_definitions(ssho-shell PRIVATE WIN32_LEAN_AND_MEAN NOMINMAX)
    set_property(DIRECTORY APPEND PROPERTY CMAKE_CONFIGURE_DEPENDS windows/pwsh_integration.ps1)
    file(READ "${CMAKE_CURRENT_SOURCE_DIR}/windows/pwsh_integration.ps1" PWSH_INTEGRATION)
    configure_file(windows/pwsh.hpp.in pwsh.hpp @ONLY)

    target_include_directories(ssho-shell PRIVATE "${CMAKE_CURRENT_BINARY_DIR}")

    target_link_libraries(ssho-shell PRIVATE
        CorePTY::CorePTY
        crypt32)
    target_sources(ssho-shell PRIVATE
        windows/local.cpp
        windows/shell.cpp
        ../common/process_windows.cpp
        ../common/process_tree_windows.cpp)
else()
    target_sources(ssho-pty PRIVATE posix/worker.cpp posix/client_io.cpp)
    target_sources(ssho-shell PRIVATE
        posix/local.cpp
        ../common/process_linux.cpp
        ../common/process_tree_linux.cpp)
    target_link_libraries(ssho-shell PRIVATE llfio::llfio)
    target_link_libraries(ssho-pty PRIVATE llfio::llfio)
endif()

install(TARGETS ssho-pty ssho-shell RUNTIME DESTINATION . COMPONENT ssho)
