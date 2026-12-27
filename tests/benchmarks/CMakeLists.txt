add_executable(ssho-loopback-bench EXCLUDE_FROM_ALL loopback.cpp)
target_link_libraries(ssho-loopback-bench PRIVATE ssho-transport)
add_custom_target(benchmark-loopback COMMAND ssho-loopback-bench VERBATIM)

add_executable(ssho-mount-bench EXCLUDE_FROM_ALL mount.cpp)
target_link_libraries(ssho-mount-bench PRIVATE ssho-sftp)
target_include_directories(ssho-mount-bench PRIVATE ../mount)
if(WIN32)
    target_sources(ssho-mount-bench PRIVATE mount_windows.cpp)
    target_compile_definitions(ssho-mount-bench PRIVATE WIN32_LEAN_AND_MEAN NOMINMAX)
    target_link_libraries(ssho-mount-bench PRIVATE WIL::WIL)
else()
    target_sources(ssho-mount-bench PRIVATE mount_linux.cpp)
endif()

set(SSHO_MOUNT_SAMPLES 100 CACHE STRING "Samples per mount benchmark")
add_custom_target(benchmark-mount DEPENDS ssho-export ssho-mount-bench)
foreach(op stat readdir open-small-read watch-ack watch-change)
    add_custom_command(TARGET benchmark-mount POST_BUILD
        COMMAND ssho-mount-bench $<TARGET_FILE:ssho-export> ${op} ${SSHO_MOUNT_SAMPLES}
        VERBATIM)
endforeach()

add_custom_target(benchmark-mount-rpc DEPENDS ssho-export ssho-mount-bench)
foreach(op stat readdir open-small-read watch-ack watch-change)
    add_custom_command(TARGET benchmark-mount-rpc POST_BUILD
        COMMAND ssho-mount-bench $<TARGET_FILE:ssho-export> ${op} ${SSHO_MOUNT_SAMPLES}
        COMMAND ssho-mount-bench $<TARGET_FILE:ssho-export> rpc-${op} ${SSHO_MOUNT_SAMPLES}
        VERBATIM)
endforeach()
