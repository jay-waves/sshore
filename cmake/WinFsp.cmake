include(FetchContent)

FetchContent_Declare(winfsp_headers
    URL https://codeload.github.com/winfsp/winfsp/zip/refs/tags/v2.2
    URL_HASH SHA256=eded5e0ca5c615ed1e3a8cb7fe91257ae9f7525068e786ad152d02558e5d7bb5
    DOWNLOAD_EXTRACT_TIMESTAMP TRUE)
FetchContent_MakeAvailable(winfsp_headers)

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
    "-o${winfsp_sdk}" -y
    COMMAND_ERROR_IS_FATAL ANY)
set(winfsp_library "${winfsp_sdk}/winfsp_x64.lib")
set(winfsp_runtime "${winfsp_sdk}/FILE.winfsp_x64.dll.x64")
file(MAKE_DIRECTORY "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}")
set(winfsp_runtime_dll "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/winfsp-x64.dll")
file(COPY_FILE "${winfsp_runtime}" "${winfsp_runtime_dll}" ONLY_IF_DIFFERENT)

add_library(WinFsp SHARED IMPORTED GLOBAL)
set_target_properties(WinFsp PROPERTIES
    IMPORTED_IMPLIB "${winfsp_library}"
    IMPORTED_LOCATION "${winfsp_runtime_dll}"
    INTERFACE_INCLUDE_DIRECTORIES "${winfsp_headers_SOURCE_DIR}/inc")
install(FILES "${winfsp_runtime_dll}" DESTINATION . COMPONENT ssho)
install(FILES "${winfsp_sdk}/winfsp_x64.sys" DESTINATION . COMPONENT ssho)
