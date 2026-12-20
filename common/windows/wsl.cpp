#include "wsl.hpp"
#include "../try.hpp"
#include "text.hpp"
#include <wslapi.h>

using namespace ssho;

result<wil::unique_handle> ssho::wsl::launch(str_view distro, str_view command, HANDLE input, HANDLE output,
                                     HANDLE error) {
    static wil::unique_hmodule api(LoadLibraryExW(L"wslapi.dll", nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32));
    static auto start = api ? reinterpret_cast<decltype(&::WslLaunch)>(GetProcAddress(api.get(), "WslLaunch"))
                            : nullptr;
    if (!start) return std::unexpected(std::make_error_code(std::errc::function_not_supported));
    TRY_VALUE(name, windows::wide(distro));
    TRY_VALUE(program, windows::wide(command));
    wil::unique_handle process;
    auto hr = start(name.c_str(), program.c_str(), FALSE, input, output, error, process.put());
    if (FAILED(hr)) return std::unexpected(error_code(hr, std::system_category()));
    return process;
}
