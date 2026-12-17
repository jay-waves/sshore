#define WIN32_LEAN_AND_MEAN
#include <sddl.h>
#include <windows.h>
#include <winsvc.h>

#include <algorithm>
#include <cwctype>
#include <filesystem>
#include <iostream>
#include <string>
#include <vector>

namespace {
constexpr wchar_t service_name[] = L"WinFsp+ssho";
constexpr wchar_t environment_key[] =
    L"SYSTEM\\CurrentControlSet\\Control\\session Manager\\Environment";
constexpr wchar_t service_sddl[] = L"D:(A;;GA;;;SY)(A;;GA;;;BA)(A;;CCLCRP;;;AU)";

[[noreturn]] void fail(const wchar_t *operation, DWORD error = GetLastError()) {
    std::wcerr << operation << L" failed (" << error << L")\n";
    ExitProcess(error ? error : ERROR_GEN_FAILURE);
}

std::wstring executable_directory() {
    std::vector<wchar_t> path(32768);
    DWORD size = GetModuleFileNameW(nullptr, path.data(), static_cast<DWORD>(path.size()));
    if (!size || size == path.size())
        fail(L"GetModuleFileNameW");
    return std::filesystem::path(std::wstring(path.data(), size)).parent_path().wstring();
}

std::wstring driver_path(const std::wstring &dir) {
    return L"\\??\\" + (std::filesystem::path(dir) / L"winfsp_x64.sys").wstring();
}

bool equal_path(std::wstring left, std::wstring right) {
    std::replace(left.begin(), left.end(), L'/', L'\\');
    std::replace(right.begin(), right.end(), L'/', L'\\');
    while (left.size() > 1 && left.back() == L'\\')
        left.pop_back();
    while (right.size() > 1 && right.back() == L'\\')
        right.pop_back();
    return _wcsicmp(left.c_str(), right.c_str()) == 0;
}

void set_service_acl(SC_HANDLE service) {
    PSECURITY_DESCRIPTOR descriptor = nullptr;
    if (!ConvertStringSecurityDescriptorToSecurityDescriptorW(service_sddl, SDDL_REVISION_1,
                                                              &descriptor, nullptr))
        fail(L"ConvertStringSecurityDescriptorToSecurityDescriptorW");
    BOOL ok = SetServiceObjectSecurity(service, DACL_SECURITY_INFORMATION, descriptor);
    DWORD error = ok ? ERROR_SUCCESS : GetLastError();
    LocalFree(descriptor);
    if (!ok)
        fail(L"SetServiceObjectSecurity", error);
}

void install_service(const std::wstring &image) {
    SC_HANDLE scm =
        OpenSCManagerW(nullptr, nullptr, SC_MANAGER_CONNECT | SC_MANAGER_CREATE_SERVICE);
    if (!scm)
        fail(L"OpenSCManagerW");
    SC_HANDLE service = OpenServiceW(scm, service_name, SERVICE_QUERY_CONFIG | WRITE_DAC);
    if (service) {
        DWORD needed = 0;
        QueryServiceConfigW(service, nullptr, 0, &needed);
        std::vector<BYTE> buffer(needed);
        auto config = reinterpret_cast<QUERY_SERVICE_CONFIGW *>(buffer.data());
        if (!needed || !QueryServiceConfigW(service, config, needed, &needed))
            fail(L"QueryServiceConfigW");
        if (config->dwServiceType != SERVICE_FILE_SYSTEM_DRIVER ||
            !equal_path(config->lpBinaryPathName, image))
            fail(L"Service name is owned by another driver", ERROR_SERVICE_EXISTS);
        set_service_acl(service);
    } else {
        DWORD error = GetLastError();
        if (error != ERROR_SERVICE_DOES_NOT_EXIST)
            fail(L"OpenServiceW", error);
        service =
            CreateServiceW(scm, service_name, L"ssho WinFsp",
                           SERVICE_QUERY_CONFIG | SERVICE_QUERY_STATUS | SERVICE_START |
                               SERVICE_STOP | DELETE | WRITE_DAC,
                           SERVICE_FILE_SYSTEM_DRIVER, SERVICE_DEMAND_START, SERVICE_ERROR_NORMAL,
                           image.c_str(), nullptr, nullptr, nullptr, nullptr, nullptr);
        if (!service)
            fail(L"CreateServiceW");
        set_service_acl(service);
    }
    CloseServiceHandle(service);
    CloseServiceHandle(scm);
}

void update_machine_path(const std::wstring &dir, bool add) {
    HKEY key = nullptr;
    if (RegOpenKeyExW(HKEY_LOCAL_MACHINE, environment_key, 0, KEY_QUERY_VALUE | KEY_SET_VALUE,
                      &key) != ERROR_SUCCESS)
        fail(L"RegOpenKeyExW");
    DWORD type = 0, bytes = 0;
    LONG result = RegQueryValueExW(key, L"Path", nullptr, &type, nullptr, &bytes);
    if (result != ERROR_SUCCESS && result != ERROR_FILE_NOT_FOUND)
        fail(L"RegQueryValueExW", result);
    std::wstring value;
    if (bytes) {
        std::vector<wchar_t> buffer(bytes / sizeof(wchar_t) + 1);
        result = RegQueryValueExW(key, L"Path", nullptr, &type,
                                  reinterpret_cast<BYTE *>(buffer.data()), &bytes);
        if (result != ERROR_SUCCESS)
            fail(L"RegQueryValueExW", result);
        value.assign(buffer.data());
    }
    std::vector<std::wstring> entries;
    size_t start = 0;
    while (start <= value.size()) {
        size_t end = value.find(L';', start);
        auto entry = value.substr(start, end == std::wstring::npos ? end : end - start);
        if (!entry.empty() && !equal_path(entry, dir))
            entries.push_back(std::move(entry));
        if (end == std::wstring::npos)
            break;
        start = end + 1;
    }
    if (add)
        entries.push_back(dir);
    std::wstring updated;
    for (const auto &entry : entries) {
        if (!updated.empty())
            updated += L';';
        updated += entry;
    }
    result = RegSetValueExW(key, L"Path", 0, REG_EXPAND_SZ,
                            reinterpret_cast<const BYTE *>(updated.c_str()),
                            static_cast<DWORD>((updated.size() + 1) * sizeof(wchar_t)));
    RegCloseKey(key);
    if (result != ERROR_SUCCESS)
        fail(L"RegSetValueExW", result);
    SendMessageTimeoutW(HWND_BROADCAST, WM_SETTINGCHANGE, 0,
                        reinterpret_cast<LPARAM>(L"Environment"), SMTO_ABORTIFHUNG, 5000, nullptr);
}

void remove_service(const std::wstring &image) {
    SC_HANDLE scm = OpenSCManagerW(nullptr, nullptr, SC_MANAGER_CONNECT);
    if (!scm)
        fail(L"OpenSCManagerW");
    SC_HANDLE service = OpenServiceW(
        scm, service_name, SERVICE_QUERY_CONFIG | SERVICE_QUERY_STATUS | SERVICE_STOP | DELETE);
    if (!service) {
        DWORD error = GetLastError();
        CloseServiceHandle(scm);
        if (error == ERROR_SERVICE_DOES_NOT_EXIST)
            return;
        fail(L"OpenServiceW", error);
    }
    DWORD needed = 0;
    QueryServiceConfigW(service, nullptr, 0, &needed);
    std::vector<BYTE> buffer(needed);
    auto config = reinterpret_cast<QUERY_SERVICE_CONFIGW *>(buffer.data());
    if (!needed || !QueryServiceConfigW(service, config, needed, &needed))
        fail(L"QueryServiceConfigW");
    if (config->dwServiceType != SERVICE_FILE_SYSTEM_DRIVER ||
        !equal_path(config->lpBinaryPathName, image))
        fail(L"Refusing to remove a service owned by another driver", ERROR_ACCESS_DENIED);
    SERVICE_STATUS status{};
    if (!QueryServiceStatus(service, &status))
        fail(L"QueryServiceStatus");
    if (status.dwCurrentState != SERVICE_STOPPED && status.dwCurrentState != SERVICE_STOP_PENDING &&
        !ControlService(service, SERVICE_CONTROL_STOP, &status)) {
        const DWORD error = GetLastError();
        if (error != ERROR_SERVICE_NOT_ACTIVE && error != ERROR_SERVICE_CANNOT_ACCEPT_CTRL)
            fail(L"ControlService", error);
    }
    // Deletion is deferred by the SCM until the driver is stopped and all
    // service handles are closed. Do not fail MSI removal while an in-use
    // filesystem driver is still completing its stop request.
    if (!DeleteService(service))
        fail(L"DeleteService");
    CloseServiceHandle(service);
    CloseServiceHandle(scm);
}
} // namespace

int wmain(int argc, wchar_t **argv) {
    if (argc != 2 || (_wcsicmp(argv[1], L"install") && _wcsicmp(argv[1], L"remove"))) {
        std::wcerr << L"Usage: ssho-setup.exe install|remove\n";
        return ERROR_INVALID_PARAMETER;
    }
    const auto dir = executable_directory();
    const auto image = driver_path(dir);
    if (_wcsicmp(argv[1], L"install") == 0) {
        install_service(image);
        update_machine_path(dir, true);
    } else {
        remove_service(image);
        update_machine_path(dir, false);
    }
    return 0;
}
