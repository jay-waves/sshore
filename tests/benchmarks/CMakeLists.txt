# Only the in-process benchmark needs wolfSSH's server state machine.
add_executable(ssho-tunnel-bench EXCLUDE_FROM_ALL tunnel.cpp ${wolf_sources})
add_transport_sources(ssho-tunnel-bench)
target_include_directories(ssho-tunnel-bench PRIVATE ../../tunnel)
target_link_libraries(ssho-tunnel-bench PRIVATE wolf-crypto)
add_custom_target(benchmark-tunnel
    COMMAND ssho-tunnel-bench channel/check
    COMMAND ssho-tunnel-bench
    COMMAND ssho-tunnel-bench bulk/backpressure
    VERBATIM)

add_executable(ssho-loopback-bench EXCLUDE_FROM_ALL loopback.cpp)
target_link_libraries(ssho-loopback-bench PRIVATE ssho-transport)
add_custom_target(benchmark-loopback COMMAND ssho-loopback-bench VERBATIM)

add_executable(ssho-mount-bench EXCLUDE_FROM_ALL mount.cpp)
target_link_libraries(ssho-mount-bench PRIVATE ssho-mount-core mount-process)
target_include_directories(ssho-mount-bench PRIVATE ../mount)
if(WIN32)
    add_executable(ssho-mounted-bench EXCLUDE_FROM_ALL mounted.cpp)
    target_link_libraries(ssho-mounted-bench PRIVATE WIL::WIL)
    target_compile_definitions(ssho-mount-bench PRIVATE WIN32_LEAN_AND_MEAN NOMINMAX)
endif()

set(SSHO_MOUNT_SAMPLES 100 CACHE STRING "Samples per mount benchmark")
add_custom_target(benchmark-mount DEPENDS ssho-export ssho-mount-bench)
foreach(op stat readdir open-small-read watch-ack watch-change)
    add_custom_command(TARGET benchmark-mount POST_BUILD
        COMMAND ssho-mount-bench $<TARGET_FILE:ssho-export> ${op} ${SSHO_MOUNT_SAMPLES}
        VERBATIM)
endforeach()
