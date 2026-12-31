#include "wsl.hpp"
#include "../try.hpp"
#include "text.hpp"
#include <wslapi.h>

using namespace ssho;

namespace {
HMODULE wsl_api() {
    static wil::unique_hmodule api(LoadLibraryExW(L"wslapi.dll", nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32));
    return api.get();
}
}

expected<wil::unique_handle> ssho::wsl::launch(str_view distro, str_view command, HANDLE input, HANDLE output,
                                            HANDLE error) {
    auto api = wsl_api();
    static auto start = api ? reinterpret_cast<decltype(&::WslLaunch)>(GetProcAddress(api, "WslLaunch"))
                            : nullptr;
    if (!start) return unexpected_error(std::errc::function_not_supported);
    TRY_VALUE(name, windows::wide(distro));
    TRY_VALUE(program, windows::wide(command));
    wil::unique_handle process;
    auto hr = start(name.c_str(), program.c_str(), FALSE, input, output, error, process.put());
    if (FAILED(hr)) return std::unexpected(error_code(hr, std::system_category()));
    return process;
}
