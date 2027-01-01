#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "mount_process.hpp"
#include "mount_loop.hpp"
#include "mount_client.hpp"
#include "ssh_client.hpp"
#include "sfs_codec.hpp"
#include "byte_order.hpp"
#include <chrono>
#include <cstdlib>
#include <format>
#include <fstream>

namespace ssho {
int probe_rpc(bool);
void check_stream(mount_client &, str_view);

namespace {
namespace fs = std::filesystem;

void write(const fs::path &path, str_view data = {}) {
    std::ofstream out(path, std::ios::binary);
    out.exceptions(std::ios::badbit | std::ios::failbit);
    if (!data.empty()) out.write(data.data(), data.size());
    out.close();
}

void expect(const fs::path &path, str_view data) {
    std::ifstream in(path, std::ios::binary);
    str actual(data.size(), 0);
    if (!in.read(actual.data(), actual.size()) || actual != data || in.peek() != EOF)
        throw std::runtime_error("unexpected file contents after export");
}

// Hold WATCH acknowledgement until GETATTR completes. Inject overflow before READDIR.
task<results<usize>> reset_before_list(mount_pipes &pipes, capy::mutable_buffer dst) {
    static str pending;
    static u32 held{};
    static bool injected{};
    auto frame = [&pipes]() -> task<str> {
        str bytes(4, 0);
        for (usize pos = 0; pos < bytes.size();) {
            auto [ec, n] = co_await pipes.read_some({bytes.data() + pos, bytes.size() - pos});
            if (ec || !n) throw std::runtime_error("incomplete RPC frame");
            pos += n;
            if (pos == 4) {
                auto len = load_uint<u32>(bytes.data());
                if (len < 5 || len > sfs::max_frame) throw std::runtime_error("invalid RPC size");
                bytes.resize(4 + len);
            }
        }
        co_return bytes;
    };
    if (pending.empty()) {
        pending = co_await frame();
        auto kind = sfs::result(u8(pending[4]));
        if (!held && kind == sfs::result::subscribed) {
            held = load_uint<u32>(pending.data() + 5);
            auto lookup = co_await frame();
            if (u8(lookup[4]) != u8(sfs::result::attrs)) throw std::runtime_error("missing pipelined lookup");
            pending = lookup + pending;
        }
        if (!injected && (kind == sfs::result::chunk || kind == sfs::result::end)) {
            if (!held) throw std::runtime_error("missing watch");
            str reset;
            sfs::start_frame(reset, u8(sfs::result::chunk));
            reset.push_back(1);
            sfs::finish_frame(reset, held);
            pending.insert(0, reset);
            injected = true;
        }
    }
    auto n = pending.copy(static_cast<char *>(dst.data()), dst.size());
    pending.erase(0, n);
    co_return {error_code{}, n};
}

int exercise(const fs::path &exe, str_view name, const fs::path &base) {
#ifdef _WIN32
    auto dir = base.native();
    if (!dir.starts_with(LR"(\\?\)"))
        dir = dir.starts_with(LR"(\\)") ? LR"(\\?\UNC\)" + dir.substr(2) : LR"(\\?\)" + dir;
    mount_fixture files(dir);
#else
    mount_fixture files(base);
#endif
    auto root = files.root / "root";
    if (name == "remove") root /= fs::path(str(130, 'a')) / str(130, 'b');
    fs::create_directories(root);
    if (name != "remove") fs::current_path(root);
    if (name == "rpc-files") {
        for (int i = 0; i < 2048; ++i) write(std::format("{:0110}", i));
    } else if (name == "rpc-read-only") {
        write("file", "data");
    } else if (name == "handles") {
        write("before", "old");
        write("replacement", "fresh");
    } else if (name == "paths") {
        write("../outside", "private");
    } else if (name == "outside-link" || name == "resolve-link") {
        fs::create_directory("sub");
        write("../secret", "secret");
        error_code ec;
        if (name == "outside-link") fs::create_directory_symlink("..", "link", ec);
        else fs::create_directory_symlink("sub", "alias", ec);
        if (ec == std::errc::permission_denied || ec == std::errc::operation_not_permitted
#ifdef _WIN32
            || ec.value() == 1314
#endif
        ) return 77;
        if (ec) throw std::system_error(ec);
    } else if (name.starts_with("watch")) {
        write("item");
        write("bulk", str(2 << 20, 0));
    } else if (name == "boundaries") {
        fs::path deep = root;
        for (int i = 0; i < 36; ++i) deep /= "segment";
        fs::create_directories(deep);
        write(deep / "visible", "ok");
        for (auto hidden : {".ssho", "n"}) {
            fs::create_directory(hidden);
            write(fs::path(hidden) / "private", "ok");
        }
        error_code ec;
        fs::create_directory_symlink("n", "redirect", ec);
    }

    const bool readonly = name.starts_with("watch") || name == "rpc-read-only";
    with_export(exe, {root, readonly, name == "boundaries"}, [&] {
        if (name.starts_with("rpc-")) {
            if (probe_rpc(readonly)) throw std::runtime_error("RPC probe failed");
            return;
        }
        csio::io_context context{1};
        mount_loop loop(context, mount_loop::mode::rpc);
        if (name == "watch-reset") loop.read_filter = reset_before_list;
        mount_client remote(loop);
        check_stream(remote, name);
    });

    if (name == "handles") {
        expect(u8"数据.txt", "replacement");
        expect("before", "fresh");
        auto time = std::chrono::clock_cast<std::chrono::system_clock>(fs::last_write_time("after"));
        if (std::chrono::round<std::chrono::seconds>(time.time_since_epoch()).count() != 1700000100)
            throw std::runtime_error("incorrect moved timestamp");
    } else if (name == "paths") expect("sub/target", "sou");
    else if (name == "rpc-read-only") expect("file", "data");
    else if (name == "remove" && fs::exists(root / "sub")) throw std::runtime_error("directory survived removal");
    else if (name == "rpc-files" && std::ranges::distance(fs::directory_iterator(".")) != 2048)
        throw std::runtime_error("unexpected directory size");
    return 0;
}
} // namespace

int local_probe(const char *program, str_view name) {
    initialize_network();
    auto exe = std::filesystem::absolute(program);
    int rc = exercise(exe, name, std::filesystem::temp_directory_path());
    if (!rc && name == "boundaries")
        if (auto unc = std::getenv("SSHO_TEST_UNC_ROOT"); unc && *unc)
            return exercise(exe, name, unc);
    return rc;
}
} // namespace ssho
