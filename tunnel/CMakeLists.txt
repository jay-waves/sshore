add_executable(ssho-capture tunnel_main.cpp)
add_executable(ssho-forward tunnel_main.cpp forward_main.cpp)

if(WIN32)
    set(tunnel_platform windows)
    include(WinDivert)
    target_sources(ssho-capture PRIVATE
        windows/capture_main.cpp windows/divert.cpp windows/divert_tcp.cpp)
    target_link_libraries(ssho-capture PRIVATE ssho-vsock WinDivert shell32 ole32)
    target_link_libraries(ssho-forward PRIVATE ws2_32)
    ssho_copy_windivert(ssho-capture)
else()
    set(tunnel_platform linux)
    find_library(LIBBPF_LIBRARY NAMES bpf libbpf.so.1 REQUIRED)
    target_sources(ssho-capture PRIVATE
        posix/capture_main.cpp linux/ebpf.cpp linux/ebpf_tunnel.cpp)
    set_property(SOURCE linux/ebpf.cpp APPEND PROPERTY OBJECT_DEPENDS
        "${CMAKE_CURRENT_SOURCE_DIR}/linux/bpf/tunless_bpf.o")
    target_compile_definitions(ssho-capture PRIVATE
        SSHO_BPF_OBJECT_PATH="${CMAKE_CURRENT_SOURCE_DIR}/linux/bpf/tunless_bpf.o")
    target_link_libraries(ssho-capture PRIVATE Threads::Threads "${LIBBPF_LIBRARY}")
    target_link_libraries(ssho-forward PRIVATE ssho-vsock)
endif()

foreach(target ssho-capture ssho-forward)
    target_compile_definitions(${target} PRIVATE SSHO_WORKER="${target}")
    target_include_directories(${target} PRIVATE . ${tunnel_platform})
    target_link_libraries(${target} PRIVATE ssho-transport cxxopts::cxxopts)
    if(WIN32)
        target_compile_definitions(${target} PRIVATE NOMINMAX WIN32_LEAN_AND_MEAN)
    endif()
endforeach()

install(TARGETS ssho-capture ssho-forward RUNTIME DESTINATION . COMPONENT ssho)
