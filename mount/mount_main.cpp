#include "ssh_client.hpp"
#include "mount_link.hpp"
#include <algorithm>
#include <fcntl.h>
#include <libssh/libssh.h>
#include "stdio_stream.hpp"
#include <iostream>
#include <spdlog/sinks/stdout_color_sinks.h>
#include <spdlog/spdlog.h>
using namespace ssho;
#include "mount_sftp.hpp"
#include "mount_io.hpp"
#include "mount_options.hpp"

void ssho::mount_lifetime::announce(sftp_mount &remote) {
    if (ready)
        return;
    if (stream) {
        ready = remote.mounted(destination);
        disconnected = !ready;
        return;
    }
    std::cout << "ready";
    if (!destination.empty())
        std::cout << ' ' << destination;
    std::cout << std::endl;
    ready = true;
}

void ssho::mount_lifetime::wait(sftp_mount &remote, std::stop_token stop) {
    using namespace std::chrono_literals;
    auto check = steady_clock::now() + 10s;
    while (!disconnected && !stop.stop_requested()) {
        if (stream) {
            // Incoming bytes belong to the SFTP decoder. Only EOF requests unmount.
            if (mount_stream_failed() || stream_stopped(stop_pipe))
                return;
        } else if (managed && mount_stopped())
            return;
        if (steady_clock::now() >= check) {
            if (!remote.connected()) {
                disconnected = true;
                return;
            }
            check = steady_clock::now() + 10s;
        }
        std::this_thread::sleep_for(100ms);
    }
}

namespace {
int run_mount(int argc, char **argv) {
    cxxopts::Options options("ssho-mount", "SFTP mount");
    options.add_options()("h,help", "Show help")
        ("mount-point", "Local mount point", cxxopts::value<std::string>())
        ("remote-root", "SFTP directory (relative paths and ~ start at login home)", cxxopts::value<std::string>());
    options.add_options()("read-only", "Disable remote changes (default allows writes and deletion)");
    options.add_options()("visit-history", "Read-only directory history file", cxxopts::value<str>());
    add_mount_options(options);
    options.add_options()("managed", "Wait for daemon approval before mounting");
    options.add_options()("stop-pipe", "Inherited reverse mount control pipe", cxxopts::value<std::uintptr_t>());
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
    const bool measure = args["stats"].as<bool>();
    auto serve = [&](sftp_mount &remote, const str &point, mount_lifetime &lifetime) {
        if (args.count("visit-history"))
            lifetime.visit_history = required("visit-history");
        int rc = serve_mount(remote, point, lifetime);
        remote.stop_prefetch();
        if (remote.measuring())
            remote.report(std::cerr);
        return lifetime.disconnected ? transport_lost : rc;
    };
    initialize_network();
    if (argc == 1 || args.count("stop-pipe")) {
        if (args.count("stop-pipe") && (args.arguments().size() != 1 || !args["stop-pipe"].as<std::uintptr_t>()))
            throw std::invalid_argument("Expected only an inherited stop pipe");
        if (!configure_binary_stdio())
            throw std::runtime_error("Cannot configure SFTP stream");
        const auto control = args.count("stop-pipe") ? args["stop-pipe"].as<std::uintptr_t>() : 0;
        auto stream = start_mount_stream(control);
        std::unique_ptr<ssh_session_struct, decltype(&ssh_free)> codec(ssh_new(), ssh_free);
        if (!codec)
            throw std::bad_alloc{};
        csio::io_context context{1};
        sftp_mount remote(context, codec.get(), measure, read_mount_stream);
        bool ready = false;
        mount_lifetime lifetime{ready, true, remote.remote_hostname()};
        lifetime.stream = true;
        lifetime.stop_pipe = control;
        const int rc = serve(remote, {}, lifetime);
        return mount_stream_failed() ? transport_lost : rc;
    }
    ssh_options client;
    parse_ssh(client, args);
    const bool managed = args["managed"].as<bool>();
    auto point = managed && !args.count("mount-point") ? str{} : required("mount-point");
    auto root = required("remote-root");
    if (point.starts_with('-'))
        throw std::invalid_argument("Invalid mount point");
    std::string identity;
    return with_ssh(client, [&](auto &context, auto &socket, ssh_session session, bool &ready) {
        if (ready && managed && mount_stopped())
            return 0;
        ssho::sftp_mount remote(context, socket, session, root, writable, measure);
        const auto &hostname = remote.remote_hostname();
        const auto description = "prepare " + hostname + " " + socket.remote_endpoint().address().to_string()
            + (remote.uses_windows_paths() ? " windows\n" : " unix\n") + remote.remote_home()
            + "\n" + remote.remote_root();
        if (!ready) {
            identity = description;
            if (managed) {
                std::cout << description << std::endl;
                std::string action;
                if (!std::getline(std::cin, action) || action != "mount")
                    throw std::runtime_error("Mount startup cancelled");
            }
        } else if (identity != description)
            throw std::runtime_error("Mount destination changed during reconnect");
        ssho::mount_lifetime lifetime{ready, managed, hostname};
        lifetime.mirror = mirror_mount(args, point.empty());
        return serve(remote, point, lifetime);
    }, managed ? mount_stopped : nullptr);
}
} // namespace

int ssho::mount_main(int argc, char **argv) {
    spdlog::set_default_logger(spdlog::stderr_color_mt("mount"));
    try {
        return run_mount(argc, argv);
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
