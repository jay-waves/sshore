#include "export_fs.hpp"

#include <algorithm>
#include <tuple>
#ifdef _WIN32
#include <mbedtls/sha256.h>
#else
#include <openssl/evp.h>
#endif

namespace ssho::export_fs {
namespace {
class sha256 {
#ifdef _WIN32
    mbedtls_sha256_context ctx{};
#else
    box<EVP_MD_CTX, decltype(&EVP_MD_CTX_free)> ctx{EVP_MD_CTX_new(), EVP_MD_CTX_free};
#endif
public:
    sha256() {
#ifdef _WIN32
        mbedtls_sha256_init(&ctx);
#endif
    }
    sha256(const sha256 &) = delete;
    sha256 &operator=(const sha256 &) = delete;
    ~sha256() {
#ifdef _WIN32
        mbedtls_sha256_free(&ctx);
#endif
    }

    void start() {
#ifdef _WIN32
        if (mbedtls_sha256_starts(&ctx, 0) != 0)
#else
        if (!ctx || EVP_DigestInit_ex(ctx.get(), EVP_sha256(), nullptr) != 1)
#endif
            throw std::system_error(std::make_error_code(std::errc::io_error), "Cannot initialize SHA-256");
    }

    void update(const u8 *data, usize size) {
#ifdef _WIN32
        if (mbedtls_sha256_update(&ctx, data, size) != 0)
#else
        if (EVP_DigestUpdate(ctx.get(), data, size) != 1)
#endif
            throw std::system_error(std::make_error_code(std::errc::io_error), "Cannot update SHA-256");
    }

    arr<u8, 32> finish() {
        arr<u8, 32> digest{};
#ifdef _WIN32
        if (mbedtls_sha256_finish(&ctx, digest.data()) != 0)
#else
        if (EVP_DigestFinal_ex(ctx.get(), digest.data(), nullptr) != 1)
#endif
            throw std::system_error(std::make_error_code(std::errc::io_error), "Cannot finish SHA-256");
        return digest;
    }
};

auto version(const file &f) {
    using want = io::stat_t::want;
    io::stat_t st(f, want::ino | want::size | want::mtim | want::ctim);
    return std::tuple{st.st_size, st.st_ino, st.st_mtim, st.st_ctim};
}
} // namespace

bool match_sha256(const base &root, const path &name, str_view expected) {
    auto f = open_file(root, name, access::read);
    auto before = version(f);
    const auto size = std::get<0>(before);
    sha256 hash;
    hash.start();
    vec<u8> block(128 * 1024);
    for (u64 offset = 0; offset < size;) {
        const auto length = std::min<u64>(block.size(), size - offset);
        auto n = f.read(offset, {{reinterpret_cast<io::byte *>(block.data()), length}}).value();
        if (!n)
            return false;
        hash.update(block.data(), n);
        offset += n;
    }
    const auto digest = hash.finish();
    if (str_view(reinterpret_cast<const char *>(digest.data()), digest.size()) != expected)
        return false;
    // A replacement can leave the original handle unchanged.
    return before == version(f) && before == version(open_file(root, name, access::inspect));
}
} // namespace ssho::export_fs
