#include "wsl.hpp"
#include "text.hpp"
#include <wil/result.h>
#include <wslapi.h>
#include <stdexcept>

using namespace ssho;

wil::unique_handle ssho::wsl::launch(str_view distro, str_view command, HANDLE input, HANDLE output,
                                     HANDLE error) {
    static wil::unique_hmodule api(LoadLibraryExW(L"wslapi.dll", nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32));
    static auto start = api ? reinterpret_cast<decltype(&::WslLaunch)>(GetProcAddress(api.get(), "WslLaunch"))
                            : nullptr;
    if (!start) throw std::runtime_error("WslLaunch unavailable");
    wil::unique_handle process;
    THROW_IF_FAILED(start(windows::wide(distro).c_str(), windows::wide(command).c_str(),
                          FALSE, input, output, error, process.put()));
    return process;
}
