include_guard(GLOBAL)
include(cmake/Native.cmake)
include(cmake/Libssh.cmake)
include(cmake/CppDependencies.cmake)

add_library(ssho-transport STATIC common/ssh_client.cpp common/ssh_channel_stream.cpp)
target_include_directories(ssho-transport PUBLIC common)
target_link_libraries(ssho-transport PUBLIC ssho::ssh)
