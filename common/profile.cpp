#include "profile.hpp"
#include <cstdio>
#include <cstdlib>
#include <string_view>
#ifdef _WIN32
#include <windows.h>
#include <psapi.h>
#else
#include <sys/resource.h>
#endif

namespace ssho {
using namespace std::chrono;

worker_profile::worker_profile(const char *name) : worker(nullptr) {
    auto value = std::getenv("SSHO_PROFILE");
    if (value && std::string_view(value) == "1") {
        worker = name;
        start = steady_clock::now();
    }
}

worker_profile::~worker_profile() {
    if (!worker) return;
    const auto wall = duration<double, std::milli>(steady_clock::now() - start).count();
#ifdef _WIN32
    FILETIME created, exited, kernel, user;
    PROCESS_MEMORY_COUNTERS memory{};
    auto process = GetCurrentProcess();
    if (!GetProcessTimes(process, &created, &exited, &kernel, &user) ||
        !GetProcessMemoryInfo(process, &memory, sizeof memory)) return;
    auto ms = [](FILETIME t) { return (t.dwHighDateTime * 4294967296.0 + t.dwLowDateTime) / 1e4; };
    auto peak = memory.PeakWorkingSetSize / 1024;
#else
    rusage usage{};
    if (getrusage(RUSAGE_SELF, &usage)) return;
    auto ms = [](timeval t) { return t.tv_sec * 1000.0 + t.tv_usec / 1000.0; };
    auto user = usage.ru_utime, kernel = usage.ru_stime;
    auto peak = usage.ru_maxrss;
#endif
    std::fprintf(stderr, R"({"type":"worker_profile","worker":"%s","wall_ms":%.3f,)"
                         R"("user_ms":%.3f,"system_ms":%.3f,"peak_rss_kib":%llu})" "\n",
                 worker, wall, ms(user), ms(kernel), static_cast<unsigned long long>(peak));
}
} // namespace ssho
