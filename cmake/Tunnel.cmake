add_executable(ssho-tunnel
    tunnel/tunnel_main.cpp
    tunnel/yamux.cpp
    tunnel/tunnel_server.cpp
    tunnel/tunnel_client.cpp
    tunnel/divert_windows.cpp
    tunnel/divert_tcp_windows.cpp)
target_include_directories(ssho-tunnel PRIVATE common)
target_link_libraries(ssho-tunnel PRIVATE
    ssho::ssh
    WinDivert ws2_32)
ssho_copy_windivert(ssho-tunnel)
install(TARGETS ssho-tunnel RUNTIME DESTINATION . COMPONENT ssho)
