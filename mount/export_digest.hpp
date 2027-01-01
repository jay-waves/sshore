#pragma once

#include "export_fs.hpp"
#include <algorithm>
#include <stdexcept>
#include <tuple>
#include <wolfssl/wolfcrypt/sha256.h>

namespace ssho::export_fs {
inline bool match_digest(const fio::path_handle &root, const path &name, str_view expected, auto version) {
    auto f = fio::open_file(root, name, fio::access::read);
    auto before = version(f);
    const auto size = std::get<0>(before);
    wc_Sha256 hash{};
    auto check = [](int rc) {
        if (rc) throw std::runtime_error("SHA-256 failed");
    };
    check(wc_InitSha256(&hash));
    std::unique_ptr<wc_Sha256, decltype(&wc_Sha256Free)> cleanup(&hash, wc_Sha256Free);
    vec<u8> block(128 * 1024);
    for (u64 offset = 0; offset < size;) {
        const auto length = std::min<u64>(block.size(), size - offset);
        auto n = f.read(offset, {reinterpret_cast<char *>(block.data()), length});
        if (!n) throw std::system_error(n.error());
        if (!*n) return false;
        check(wc_Sha256Update(&hash, block.data(), u32(*n)));
        offset += *n;
    }
    arr<u8, 32> digest;
    check(wc_Sha256Final(&hash, digest.data()));
    if (str_view(reinterpret_cast<const char *>(digest.data()), digest.size()) != expected)
        return false;
    // A replacement can leave the original handle unchanged.
    return before == version(f) && before == version(fio::open_file(root, name, fio::access::inspect));
}
} // namespace ssho::export_fs
