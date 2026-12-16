# CoreHost defines libcorepty as an interface target in its top-level project.
function(ssho_add_corepty)
    add_library(ssho_corepty SHARED "${CMAKE_CURRENT_FUNCTION_LIST_DIR}/corepty_windows.cpp")
    target_link_libraries(ssho_corepty PRIVATE libcorepty conpty_static ole32 shell32)
    target_link_options(ssho_corepty PRIVATE /OPT:REF /OPT:ICF)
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
    if(SSHO_BUILD_PROBE)
        add_executable(corepty_probe "${CMAKE_CURRENT_FUNCTION_LIST_DIR}/corepty_probe.cpp")
        target_link_libraries(corepty_probe PRIVATE ssho_corepty)
    endif()
endfunction()
cmake_language(DEFER CALL ssho_add_corepty)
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
