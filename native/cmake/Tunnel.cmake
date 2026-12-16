add_executable(ssho-tunnel
    tunnel_main.cpp
    yamux.cpp
    tunnel_server.cpp
    tunnel_client.cpp
    divert_windows.cpp
    divert_tcp_windows.cpp)
target_include_directories(ssho-tunnel PRIVATE ${CMAKE_CURRENT_SOURCE_DIR})
target_link_libraries(ssho-tunnel PRIVATE
    libssh2_static Boost::corosio cxxopts::cxxopts spdlog::spdlog
    WinDivert ws2_32)
ssho_copy_windivert(ssho-tunnel)
install(TARGETS ssho-tunnel RUNTIME DESTINATION .)
