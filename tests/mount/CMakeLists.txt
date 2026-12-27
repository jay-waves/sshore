target_sources(ssho-native-tests PRIVATE cache.cpp path.cpp transport.cpp snappy.cpp fs_rpc.cpp
    ../../mount/snappy_frame.cpp)
target_include_directories(ssho-native-tests PRIVATE ../../mount)
target_link_libraries(ssho-native-tests PRIVATE snappy crc32c unordered_dense::unordered_dense)
if(WIN32)
    target_sources(ssho-native-tests PRIVATE mirror_windows.cpp load_windows.cpp)
    target_link_libraries(ssho-native-tests PRIVATE WinFsp)
endif()

add_executable(ssho-sftp-probe EXCLUDE_FROM_ALL probe.cpp watch_probe.cpp v3_probe.cpp rpc_probe.cpp)
target_link_libraries(ssho-sftp-probe PRIVATE ssho-sftp)
