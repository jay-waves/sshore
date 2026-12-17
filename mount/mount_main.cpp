#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "ssh_client.hpp"
#include <algorithm>
#include <fcntl.h>
#include <libssh/libssh.h>
#include "stdio_stream.hpp"
#include <iostream>
#include <spdlog/sinks/stdout_color_sinks.h>
#include <spdlog/spdlog.h>
using namespace ssho;
#include "mount_sftp.hpp"
#ifdef _WIN32
#include <windows.h>
#else
#include <poll.h>
#endif

void ssho::mount_lifetime::announce() {
    if (!ready) {
        // stdout carries only SFTP packets when the peer supplied the stream.
        auto &out = stream ? std::cerr : std::cout;
        out << "ready";
        if (!destination.empty())
            out << ' ' << destination;
        out << std::endl;
        ready = true;
    }
}

bool ssho::mount_lifetime::stopped() {
#ifdef _WIN32
    DWORD available{};
    return !PeekNamedPipe(GetStdHandle(STD_INPUT_HANDLE), nullptr, 0, nullptr, &available, nullptr)
           || available != 0;
#else
    pollfd input{STDIN_FILENO, POLLIN, 0};
    return poll(&input, 1, 0) > 0;
#endif
}

void ssho::mount_lifetime::wait(sftp_mount &remote, std::stop_token stop) {
    using namespace std::chrono_literals;
    auto check = std::chrono::steady_clock::now() + 10s;
    while (!stop.stop_requested()) {
        if (stream) {
            // Incoming bytes belong to the SFTP decoder. Only EOF requests unmount.
#ifdef _WIN32
            if (!PeekNamedPipe(GetStdHandle(STD_INPUT_HANDLE), nullptr, 0, nullptr, nullptr, nullptr))
                return;
#else
            pollfd input{STDIN_FILENO, 0, 0};
            if (poll(&input, 1, 0) > 0)
                return;
#endif
        } else if (managed && stopped())
            return;
        if (std::chrono::steady_clock::now() >= check) {
            if (!remote.connected()) {
                disconnected = true;
                return;
            }
            check = std::chrono::steady_clock::now() + 10s;
        }
        std::this_thread::sleep_for(100ms);
    }
}

namespace {
std::string mount_hostname(ssh_session session, csio::tcp_socket &socket) {
    try {
        return remote_hostname(session);
    } catch (const std::exception &) {
        auto address = socket.remote_endpoint().address().to_string();
        for (auto &ch : address)
            if (!((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') ||
                  (ch >= '0' && ch <= '9') || ch == '.' || ch == '-' || ch == '_'))
                ch = '-';
        return "ip-" + address;
    }
}

int run(int argc, char **argv) {
    cxxopts::Options options("ssho-mount", "SFTP mount");
    options.add_options()("h,help", "Show help")
        ("stdio", "Mount an authenticated SFTP stream from HOST", cxxopts::value<std::string>())
        ("mount-point", "Local mount point", cxxopts::value<std::string>())
        ("remote-root", "SFTP directory (relative paths and ~ start at login home)", cxxopts::value<std::string>());
    options.add_options()("read-only", "Disable remote changes (default allows writes and deletion)");
#ifdef _WIN32
    options.add_options()("mirror", "Expose the remote subtree under its full path")
                         ("windows-paths", "Map Windows drive letters and match mirror names without case");
#endif
    options.add_options()("managed", "Wait for daemon approval before mounting");
    options.add_options()("stats", "Write mount counters to stderr at shutdown");
    add_ssh_options(options);
    auto args = options.parse(argc, argv);
    if (args.count("help")) {
        std::cout << options.help() << '\n';
        return 0;
    }
    if (!args.unmatched().empty())
        throw std::invalid_argument("Unexpected argument");
    for (const auto &arg : args.arguments()) {
        if (args.count(arg.key()) > 1 && arg.key() != "known-hosts" && arg.key() != "identity-file")
            throw std::invalid_argument("Duplicate --" + arg.key());
    }
    auto required = [&](const std::string &name) {
        if (!args.count(name) || args[name].as<std::string>().empty())
            throw std::invalid_argument("Missing --" + name);
        return args[name].as<std::string>();
    };
    const bool writable = !args["read-only"].as<bool>();
    auto serve = [&](sftp_mount &remote, const str &point, mount_lifetime &lifetime) {
        int rc = serve_mount(remote, point, lifetime);
        if (args["stats"].as<bool>()) {
            const auto &m = remote.metrics();
            std::cerr << R"({"type":"mount_stats","stat_hits":)" << m.stat_hits
                      << R"(,"list_hits":)" << m.list_hits << R"(,"read_hits":)" << m.read_hits
                      << R"(,"read_bytes":)" << m.read_bytes << R"(,"write_bytes":)" << m.write_bytes
                      << R"(,"batches":)" << m.batches << "}" << std::endl;
        }
        return lifetime.disconnected ? transport_lost : rc;
    };
    initialize_network();
    if (args.count("stdio")) {
        for (const auto &arg : args.arguments())
            if (arg.key() != "stdio" && arg.key() != "read-only" && arg.key() != "stats")
                throw std::invalid_argument("Unexpected stream option --" + arg.key());
        auto host = required("stdio");
        if (!configure_binary_stdio())
            throw std::runtime_error("Cannot configure SFTP stream");
        std::unique_ptr<ssh_session_struct, decltype(&ssh_free)> codec(ssh_new(), ssh_free);
        if (!codec)
            throw std::bad_alloc{};
        csio::io_context context{1};
        sftp_mount remote(context, codec.get(), writable);
        bool ready = false;
        mount_lifetime lifetime{ready, true, std::move(host)};
        lifetime.stream = true;
        return serve(remote, {}, lifetime);
    }
    ssh_options client;
    parse_ssh(client, args);
    const bool managed = args["managed"].as<bool>();
    auto point = managed && !args.count("mount-point") ? str{} : required("mount-point");
    auto root = required("remote-root");
    if (point.starts_with('-'))
        throw std::invalid_argument("Invalid mount point");
    bool windows = false;
#ifdef _WIN32
    windows = args["windows-paths"].as<bool>();
#endif
    std::string identity;
    return with_ssh(client, [&](auto &context, auto &socket, ssh_session session, bool &ready) {
        if (ready && managed && ssho::mount_lifetime::stopped())
            return 0;
        const auto hostname = managed ? mount_hostname(session, socket) : std::string{};
        ssho::sftp_mount remote(context, socket, session, root, writable, managed, windows);
        if (managed) {
            const auto path = remote.remote_root();
            const auto &home = remote.remote_home();
            for (const auto &value : {std::string_view(path), std::string_view(home)})
                if (!value.starts_with('/') || value.size() > 4096 || value.find_first_of("\r\n") != value.npos)
                    throw std::runtime_error("Invalid remote directory");
            const auto description = "prepare " + hostname + " " + socket.remote_endpoint().address().to_string()
                + (remote.uses_windows_paths() ? " windows\n" : " unix\n") + home + "\n" + path;
            if (!ready) {
                identity = description;
                std::cout << description << std::endl;
                std::string action;
                if (!std::getline(std::cin, action) || action != "mount")
                    throw std::runtime_error("Mount startup cancelled");
            } else if (identity != description)
                throw std::runtime_error("Mount destination changed during reconnect");
        }
        ssho::mount_lifetime lifetime{ready, managed, hostname};
#ifdef _WIN32
        lifetime.mirror = point.empty() || args["mirror"].as<bool>();
#endif
        return serve(remote, point, lifetime);
    }, managed ? ssho::mount_lifetime::stopped : nullptr);
}
} // namespace

int main(int argc, char **argv) {
    spdlog::set_default_logger(spdlog::stderr_color_mt("mount"));
    try {
        return run(argc, argv);
    } catch (const cxxopts::exceptions::exception &error) {
        spdlog::error("{}", error.what());
    } catch (const std::invalid_argument &error) {
        spdlog::error("{}", error.what());
    } catch (const std::exception &error) {
        spdlog::error("{}", error.what());
        return 1;
    }
    return 2;
}
