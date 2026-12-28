#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include <windows.h>
#include <wil/resource.h>
#include <algorithm>
#include <chrono>
#include <filesystem>
#include <fstream>
#include <iostream>
#include <random>
#include <stdexcept>
#include <string>
#include <vector>

namespace fs = std::filesystem;
using timer = std::chrono::steady_clock;
using namespace std::chrono;
constexpr int mib = 1 << 20;

void require(bool ok) {
    if (!ok) throw std::runtime_error("mounted data or file operation mismatch");
}

void sample(const char *name, int count, auto operation) {
    std::vector<double> times(count);
    for (int i = 0; i < count; ++i) {
        auto start = timer::now();
        operation(i);
        times[i] = duration<double, std::micro>(timer::now() - start).count();
    }
    std::ranges::sort(times);
    std::cout << name << " n=" << count << " p50_us=" << times[(count - 1) / 2]
              << " p99_us=" << times[(99 * count - 1) / 100] << std::endl;
}

int wmain(int argc, wchar_t **argv) try {
    if (argc != 3) return 2;
    const fs::path root(argv[2]);
    const std::wstring mode(argv[1]);
    std::mt19937 rng(42);
    std::vector<unsigned> words(64 * mib / sizeof(unsigned));
    std::ranges::generate(words, [&] { return rng(); });
    const auto data = reinterpret_cast<const char *>(words.data());
    auto tag = [&](int i, int j) { words.front() = unsigned(i * 64 + j); };
    auto write = [&](const fs::path &path, int size) {
        std::ofstream out(path, std::ios::binary | std::ios::noreplace);
        out.exceptions(std::ios::badbit | std::ios::failbit);
        out.write(data, size);
        out.close();
    };
    auto path = [&](int i) { return root / std::to_string(i); };
    if (mode == L"prepare") {
        for (int i = 0; i < 128; ++i) {
            require(fs::create_directory(path(i)));
            for (int j = 0; j < 32; ++j) {
                tag(i, j);
                write(path(i) / std::to_string(j), 4096);
            }
            tag(i, 32);
            write(path(i) / "medium", 256 * 1024);
            write(path(i) / "direct", 256 * 1024);
        }
        tag(0, 0);
        write(root / "bulk", 64 * mib);
        return 0;
    }
    if (mode == L"write") {
        auto start = timer::now();
        write(root / "upload", 64 * mib);
        std::cout << "write_MiB_s=" << 64 / duration<double>(timer::now() - start).count() << std::endl;
        return 0;
    }
    std::string buffer(64 * mib, 0);
    auto read = [&](const fs::path &file, int size) {
        wil::unique_hfile in(CreateFileW(file.c_str(), GENERIC_READ,
            FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE, nullptr,
            OPEN_EXISTING, FILE_ATTRIBUTE_NORMAL, nullptr));
        DWORD received{};
        require(in && ReadFile(in.get(), buffer.data(), size, &received, nullptr) && received == DWORD(size));
    };
    auto verify = [&](int size) { require(std::equal(data, data + size, buffer.data())); };
    if (mode == L"verify") {
        read(root / "upload", 64 * mib);
        verify(64 * mib);
        return 0;
    }
    if (mode != L"read") return 2;
    sample("stat", 128, [&](int i) { require(fs::file_size(path(i) / "0") == 4096); });
    auto list = [&](int i) { require(std::ranges::distance(fs::directory_iterator(path(i))) == 34); };
    sample("list", 128, list);
    sample("list_again", 128, list);
    auto small = [&](int i) {
        read(path(i / 4) / std::to_string(1 + i % 4), 4096);
        tag(i / 4, 1 + i % 4);
        verify(4096);
    };
    sample("4KiB", 512, small);
    sample("4KiB_again", 512, small);
    sample("256KiB_stream", 128, [&](int i) {
        std::ifstream in(path(i) / "medium", std::ios::binary);
        require(bool(in.read(buffer.data(), 256 * 1024)));
        tag(i, 32);
        verify(256 * 1024);
    });
    sample("256KiB", 128, [&](int i) {
        read(path(i) / "direct", 256 * 1024);
        tag(i, 32);
        verify(256 * 1024);
    });
    auto start = timer::now();
    read(root / "bulk", 64 * mib);
    auto elapsed = duration<double>(timer::now() - start).count();
    tag(0, 0);
    verify(64 * mib);
    std::cout << "read_MiB_s=" << 64 / elapsed << std::endl;
} catch (const std::exception &e) {
    std::cerr << e.what() << '\n';
    return 1;
}
