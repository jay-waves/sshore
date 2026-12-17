# CoreHost defines libcorepty as an interface target in its top-level project.
function(ssho_add_corepty)
    add_library(ssho_corepty STATIC "${CMAKE_CURRENT_FUNCTION_LIST_DIR}/corepty_windows.cpp")
    target_link_libraries(ssho_corepty PRIVATE libcorepty conpty_static ole32 shell32)
    # Each PTY creates a window, but the class is registered once per process.
    set(header libpseudowindow/pseudo_window_source.hpp)
    file(READ "${CMAKE_SOURCE_DIR}/${header}" original)
    string(REPLACE "if (::RegisterClassExW(&window_class) == 0)"
        "WNDCLASSEXW existing{sizeof(WNDCLASSEXW)};
        if (::RegisterClassExW(&window_class) == 0 &&
            !(::GetLastError() == ERROR_CLASS_ALREADY_EXISTS &&
              ::GetClassInfoExW(::GetModuleHandleW(nullptr), class_name_, &existing) &&
              existing.lpfnWndProc == window_class.lpfnWndProc))"
        patched "${original}")
    if(patched STREQUAL original)
        message(FATAL_ERROR "Review CoreHost window class registration")
    endif()
    file(CONFIGURE OUTPUT "${CMAKE_BINARY_DIR}/overlay/${header}" CONTENT "${patched}" @ONLY)
    target_include_directories(ssho_corepty BEFORE PRIVATE "${CMAKE_BINARY_DIR}/overlay")
    add_custom_command(TARGET ssho_corepty POST_BUILD
        COMMAND "${CMAKE_AR}" "/OUT:${CMAKE_BINARY_DIR}/ssho_corepty_merged.lib"
            "$<TARGET_FILE:ssho_corepty>"
            "$<TARGET_FILE:conpty_static>"
            "$<TARGET_FILE:unicode>"
            "$<TARGET_FILE:unicode_ucd>"
            "$<TARGET_FILE:common>"
        VERBATIM)
    add_custom_target(ssho_corepty_bundle DEPENDS ssho_corepty)
    if(SSHO_BUILD_PROBE)
        add_executable(corepty_probe "${CMAKE_CURRENT_FUNCTION_LIST_DIR}/corepty_probe.cpp")
        target_link_libraries(corepty_probe PRIVATE ssho_corepty conpty_static unicode unicode_ucd common)
    endif()
endfunction()
cmake_language(DEFER CALL ssho_add_corepty)

function(ssho_apply_static_crt directory)
    get_property(targets DIRECTORY "${directory}" PROPERTY BUILDSYSTEM_TARGETS)
    foreach(target IN LISTS targets)
        get_target_property(target_type "${target}" TYPE)
        if(NOT target_type STREQUAL "INTERFACE_LIBRARY")
            set_property(TARGET "${target}" PROPERTY MSVC_RUNTIME_LIBRARY
                "MultiThreaded$<$<CONFIG:Debug>:Debug>")
        endif()
    endforeach()
    get_property(subdirectories DIRECTORY "${directory}" PROPERTY SUBDIRECTORIES)
    foreach(subdirectory IN LISTS subdirectories)
        ssho_apply_static_crt("${subdirectory}")
    endforeach()
endfunction()
cmake_language(DEFER DIRECTORY "${CMAKE_SOURCE_DIR}" CALL ssho_apply_static_crt "${CMAKE_SOURCE_DIR}")
# CoreHost discovers DXC and MIDLRT through the Windows SDK environment.
# Derive those paths from the SDK selected by CMake's Visual Studio generator.
if(CMAKE_VS_WINDOWS_TARGET_PLATFORM_VERSION)
    get_filename_component(_ssho_sdk
        "$ENV{ProgramFiles}/../Program Files (x86)/Windows Kits/10" ABSOLUTE)
    set(ENV{WindowsSdkDir} "${_ssho_sdk}/")
    set(ENV{WindowsSDKVersion} "${CMAKE_VS_WINDOWS_TARGET_PLATFORM_VERSION}/")
    set(ENV{WindowsSdkVerBinPath} "${_ssho_sdk}/bin/${CMAKE_VS_WINDOWS_TARGET_PLATFORM_VERSION}/")
    list(APPEND CMAKE_PROGRAM_PATH "${_ssho_sdk}/bin/${CMAKE_VS_WINDOWS_TARGET_PLATFORM_VERSION}/x64")
endif()
