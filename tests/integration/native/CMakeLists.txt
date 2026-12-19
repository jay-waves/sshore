set(root "${CMAKE_CURRENT_SOURCE_DIR}/../../..")

add_executable(mount-cache-test mount_cache.cpp)
target_include_directories(mount-cache-test PRIVATE "${root}/common" "${root}/mount")
target_link_libraries(mount-cache-test PRIVATE unordered_dense::unordered_dense)
add_test(NAME mount-cache COMMAND mount-cache-test)

add_executable(tunnel-datagram-test tunnel_datagram.cpp "${root}/tunnel/yamux.cpp")
target_include_directories(tunnel-datagram-test PRIVATE "${root}/common" "${root}/tunnel")
add_test(NAME tunnel-datagram COMMAND tunnel-datagram-test)

if(CMAKE_SYSTEM_NAME STREQUAL "Linux")
    add_executable(tunnel-pool-test tunnel_pool_linux.cpp)
    target_include_directories(tunnel-pool-test PRIVATE "${root}/common" "${root}/tunnel")
    add_test(NAME tunnel-pool COMMAND tunnel-pool-test)
endif()
