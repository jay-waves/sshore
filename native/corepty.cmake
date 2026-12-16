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
    add_executable(corepty_probe "${CMAKE_CURRENT_FUNCTION_LIST_DIR}/corepty_probe.cpp")
    target_link_libraries(corepty_probe PRIVATE ssho_corepty)
endfunction()
cmake_language(DEFER CALL ssho_add_corepty)
