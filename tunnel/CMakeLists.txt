add_executable(ssho-capture 
    tunnel_main.cpp 
    capture_main.cpp 
    tunnel_client.cpp)
add_executable(ssho-forward 
    tunnel_main.cpp 
    forward_main.cpp 
    tunnel_server.cpp)
target_link_libraries(ssho-capture PRIVATE ssho-transport)
target_link_libraries(ssho-forward PRIVATE ssho-transport)
if(WIN32)
    include(WinDivert)
    target_sources(ssho-capture PRIVATE 
        divert_windows.cpp 
        divert_tcp_windows.cpp)
    target_link_libraries(ssho-capture PRIVATE 
        ssho-vsock 
        WinDivert 
        shell32 
        ole32)
    target_link_libraries(ssho-forward PRIVATE ws2_32)
    ssho_copy_windivert(ssho-capture)
else()
    find_library(LIBBPF_LIBRARY NAMES bpf libbpf.so.1 REQUIRED)
    target_sources(ssho-capture PRIVATE
        ebpf_linux.cpp
        ebpf_tunnel_linux.cpp
    )
    target_include_directories(ssho-capture PRIVATE ../common)
    target_compile_definitions(ssho-capture PRIVATE
        SSHO_BPF_OBJECT_PATH="${CMAKE_CURRENT_SOURCE_DIR}/bpf/tunless_bpf.o"
    )
    target_link_libraries(ssho-capture PRIVATE
        Threads::Threads
        "${LIBBPF_LIBRARY}"
    )
    set_target_properties(ssho-capture PROPERTIES
        BUILD_RPATH "$ORIGIN"
        INSTALL_RPATH "$ORIGIN;/usr/lib/ssho"
    )

    target_link_libraries(ssho-forward PRIVATE ssho-vsock)
    find_library(LIBBPF_LIBRARY NAMES bpf libbpf.so.1 REQUIRED)
    add_library(ssho-native SHARED 
        ebpf_linux.cpp 
        ebpf_tunnel_linux.cpp)
endif()
install(TARGETS ssho-capture ssho-forward RUNTIME DESTINATION . COMPONENT ssho)
