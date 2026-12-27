add_library(ssho-transport STATIC ssh_client.cpp ssh_channel_stream.cpp yamux.cpp)
target_include_directories(ssho-transport PUBLIC "${CMAKE_CURRENT_SOURCE_DIR}")
target_link_libraries(ssho-transport PUBLIC
    Boost::corosio cxxopts::cxxopts spdlog::spdlog PRIVATE wolf-client)

add_library(ssho-vsock STATIC vsock.cpp)
target_include_directories(ssho-vsock PUBLIC "${CMAKE_CURRENT_SOURCE_DIR}")
if(WIN32)
    target_sources(ssho-vsock PRIVATE windows/wsl.cpp)
    target_compile_definitions(ssho-vsock PRIVATE WIN32_LEAN_AND_MEAN NOMINMAX)
    target_link_libraries(ssho-vsock PUBLIC WIL::WIL ws2_32 PRIVATE rpcrt4)
else()
    target_link_libraries(ssho-vsock PUBLIC Threads::Threads)
endif()
