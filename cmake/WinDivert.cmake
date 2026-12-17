include(FetchContent)

FetchContent_Declare(windivert_runtime
    URL https://github.com/basil00/WinDivert/releases/download/v2.2.2/WinDivert-2.2.2-A.zip
    URL_HASH SHA256=63cb41763bb4b20f600b6de04e991a9c2be73279e317d4d82f237b150c5f3f15)
FetchContent_MakeAvailable(windivert_runtime)

add_library(WinDivert SHARED IMPORTED GLOBAL)
set_target_properties(WinDivert PROPERTIES
    IMPORTED_IMPLIB "${windivert_runtime_SOURCE_DIR}/x64/WinDivert.lib"
    IMPORTED_LOCATION "${windivert_runtime_SOURCE_DIR}/x64/WinDivert.dll"
    INTERFACE_INCLUDE_DIRECTORIES "${windivert_runtime_SOURCE_DIR}/include")

function(ssho_copy_windivert target)
    add_custom_command(TARGET ${target} POST_BUILD
        COMMAND "${CMAKE_COMMAND}" -E copy_if_different
            "${windivert_runtime_SOURCE_DIR}/x64/WinDivert.dll"
            "$<TARGET_FILE_DIR:${target}>")
endfunction()

install(FILES "${windivert_runtime_SOURCE_DIR}/x64/WinDivert.dll"
    DESTINATION . COMPONENT ssho)
install(FILES "${windivert_runtime_SOURCE_DIR}/x64/WinDivert64.sys"
    DESTINATION . COMPONENT ssho)
