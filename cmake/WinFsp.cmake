include(FetchContent)

FetchContent_Declare(winfsp_runtime
    URL https://github.com/winfsp/winfsp/releases/download/v2.2/winfsp-2.2.26323.msi
    URL_HASH SHA256=36ce01f9eedbbe6842b7fb4bedc79d7d4f71983e8aceb6877b46a07b331c7e19
    DOWNLOAD_NO_EXTRACT TRUE)
FetchContent_MakeAvailable(winfsp_runtime)

find_program(SEVEN_ZIP 7z REQUIRED)
set(winfsp_sdk "${FETCHCONTENT_BASE_DIR}/winfsp-sdk")
file(MAKE_DIRECTORY "${winfsp_sdk}")
execute_process(COMMAND "${SEVEN_ZIP}" x
    "${winfsp_runtime_SOURCE_DIR}/winfsp-2.2.26323.msi"
    "-o${winfsp_sdk}" -y winfsp.h fsctl.h winfsp_x64.lib FILE.winfsp_x64.dll.x64 winfsp_x64.sys
    COMMAND_ERROR_IS_FATAL ANY)
file(COPY "${winfsp_sdk}/winfsp.h" "${winfsp_sdk}/fsctl.h" DESTINATION "${winfsp_sdk}/include/winfsp")
file(MAKE_DIRECTORY "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}")
set(winfsp_runtime_dll "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/winfsp-x64.dll")
file(COPY_FILE "${winfsp_sdk}/FILE.winfsp_x64.dll.x64" "${winfsp_runtime_dll}" ONLY_IF_DIFFERENT)

add_library(WinFsp SHARED IMPORTED GLOBAL)
set_target_properties(WinFsp PROPERTIES
    IMPORTED_IMPLIB "${winfsp_sdk}/winfsp_x64.lib"
    IMPORTED_LOCATION "${winfsp_runtime_dll}"
    INTERFACE_INCLUDE_DIRECTORIES "${winfsp_sdk}/include")
install(FILES "${winfsp_runtime_dll}" DESTINATION . COMPONENT ssho)
install(FILES "${winfsp_sdk}/winfsp_x64.sys" DESTINATION . COMPONENT ssho)
