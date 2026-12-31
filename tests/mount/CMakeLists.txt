target_sources(ssho-native-tests PRIVATE cache.cpp export_request.cpp path.cpp snappy.cpp fs_rpc.cpp
    ../../mount/snappy_frame.cpp)
target_include_directories(ssho-native-tests PRIVATE ../../mount)
target_link_libraries(ssho-native-tests PRIVATE snappy crc32c unordered_dense::unordered_dense)
if(WIN32)
    target_sources(ssho-native-tests PRIVATE mirror_windows.cpp load_windows.cpp io_windows.cpp)
    target_link_libraries(ssho-native-tests PRIVATE WinFsp WIL::WIL ole32 ssho-mount-core)
endif()

add_library(mount-process STATIC)
target_link_libraries(mount-process PRIVATE ssho-transport)
if(WIN32)
    target_sources(mount-process PRIVATE mount_process_windows.cpp)
    set(windows_cases boundaries)
    target_compile_definitions(mount-process PRIVATE WIN32_LEAN_AND_MEAN NOMINMAX)
    target_link_libraries(mount-process PRIVATE WIL::WIL ole32)
else()
    target_sources(mount-process PRIVATE mount_process_linux.cpp)
endif()

add_executable(ssho-mount-probe probe.cpp watch_probe.cpp rpc_probe.cpp stream.cpp)
target_link_libraries(ssho-mount-probe PRIVATE ssho-mount-core mount-process)
foreach(scenario rpc-files rpc-read-only handles paths directory transfer watch watch-reset
                 resolve-link outside-link remove ${windows_cases})
    add_test(NAME mount-stream-${scenario}
        COMMAND ssho-mount-probe --local $<TARGET_FILE:ssho-export> ${scenario})
    set_tests_properties(mount-stream-${scenario} PROPERTIES TIMEOUT 20 SKIP_RETURN_CODE 77)
endforeach()

if(WIN32)
    add_test(NAME mount-stream-sync-rpc
        COMMAND ssho-mount-probe --local $<TARGET_FILE:ssho-export> rpc-files)
    set_tests_properties(mount-stream-sync-rpc PROPERTIES TIMEOUT 20 ENVIRONMENT "SSHO_TEST_SYNC_PIPES=1")
endif()
