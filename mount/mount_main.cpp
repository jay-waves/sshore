#include "profile.hpp"
#include "ssh_client.hpp"
#include <algorithm>
#include <fcntl.h>
#include "stdio_stream.hpp"
#include <iostream>
#include <spdlog/sinks/stdout_color_sinks.h>
#include <spdlog/spdlog.h>
using namespace ssho;
#include "mount_client.hpp"
#include "mount_io.hpp"
#include "mount_options.hpp"

void ssho::mount_lifetime::announce(mount_client &remote) {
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

void ssho::mount_lifetime::wait(mount_client &remote, std::stop_token stop) {
    using namespace std::chrono_literals;
    auto check = steady_clock::now() + 10s;
    while (!disconnected && !stop.stop_requested()) {
        if (stream) {
            // Incoming bytes belong to the RPC decoder. Only EOF requests unmount.
            if (mount_stream_failed() || stream_stopped(stop_pipe))
                return;
        } else if (managed && mount_stopped()) {
            if (!scopes) return;
            str line;
            if (!std::getline(std::cin, line)) return;
            // One request at a time. An empty path releases this grant.
            if (line.size() < 8 || line.size() > 8 + max_root)
                throw std::runtime_error("Invalid mount control message");
            const auto key = line.substr(0, 8);
            const auto path = line.substr(8);
            auto resolved = remote.change_scope(key, path);
            if (!resolved) {
                std::cout << "error" << std::endl;
            } else {
                if (path.empty()) scopes->erase(key);
                else scopes->emplace(key, *resolved);
                std::cout << "ok " << *resolved << std::endl;
            }
        }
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
    cxxopts::Options options("ssho-mount", "RPC mount");
    options.add_options()("h,help", "Show help")
        ("scope", "Initial managed namespace task ID", cxxopts::value<std::string>())
        ("mount-point", "Local mount point", cxxopts::value<std::string>())
        ("remote-root", "RPC directory (relative paths and ~ start at login home)", cxxopts::value<std::string>());
    options.add_options()("read-only", "Disable remote changes (default allows writes and deletion)");
    add_mount_options(options);
    options.add_options()("managed", "Wait for daemon approval before mounting");
    options.add_options()("stop-pipe", "Inherited reverse mount control pipe", cxxopts::value<std::uintptr_t>());
    add_ssh_options(options);
    auto args = options.parse(argc, argv);
    if (args.count("help")) {
        std::cout << options.help() << '\n';
        return 0;
    }
    if (!args.unmatched().empty())
        throw std::invalid_argument("Unexpected argument");
    for (const auto &arg : args.arguments()) {
        if (args.count(arg.key()) > 1 && arg.key() != "host-key-sha256")
            throw std::invalid_argument("Duplicate --" + arg.key());
    }
    auto required = [&](const std::string &name) {
        if (!args.count(name) || args[name].as<std::string>().empty())
            throw std::invalid_argument("Missing --" + name);
        return args[name].as<std::string>();
    };
    worker_profile summary("ssho-mount");
    const bool writable = !args["read-only"].as<bool>();
    auto serve = [&](mount_client &remote, const str &point, mount_lifetime &lifetime) {
        int rc = serve_mount(remote, point, lifetime);
        remote.stop_prefetch();
        return lifetime.disconnected ? transport_lost : rc;
    };
    initialize_network();
    if (argc == 1 || args.count("stop-pipe")) {
        if (args.count("stop-pipe") && (args.arguments().size() != 1 || !args["stop-pipe"].as<std::uintptr_t>()))
            throw std::invalid_argument("Expected only an inherited stop pipe");
        if (!configure_binary_stdio())
            throw std::runtime_error("Cannot configure RPC stream");
        const auto control = args.count("stop-pipe") ? args["stop-pipe"].as<std::uintptr_t>() : 0;
        auto stream = start_mount_stream(control);
        csio::io_context context{1};
        mount_client remote(context, read_mount_stream);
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
    const auto initial = args.count("scope") ? required("scope") : str{};
    if (!initial.empty() && (!managed || !point.empty() || initial.size() != 8))
        throw std::invalid_argument("Invalid shared mount");
    std::map<str, str> scopes;
    // A queued scope command is not an unmount request during reconnect.
    bool (*stopped)() = managed ? mount_stopped : nullptr;
    if (!initial.empty()) stopped = [] { return stream_stopped(0); };
    std::string identity;
    return with_ssh(client, "ssho-export", [&](auto &context, auto &channel, bool &ready) {
        if (ready && stopped && stopped())
            return 0;
        const auto key = ready && !initial.empty() ? scopes.begin()->first : initial;
        const auto &requested = ready && !initial.empty() ? scopes.begin()->second : root;
        ssho::mount_client remote(context, channel, requested, writable, key);
        const auto &hostname = remote.remote_hostname();
        const auto peer = "prepare " + hostname + " " + channel.remote_endpoint().address().to_string()
            + (remote.uses_windows_paths() ? " windows\n" : " unix\n") + remote.remote_home();
        const auto description = peer + "\n" + remote.remote_root();
        const auto &expected = initial.empty() ? description : peer;
        if (!ready) {
            identity = expected;
            if (!initial.empty()) scopes.emplace(initial, remote.remote_root());
            if (managed) {
                std::cout << description << std::endl;
                std::string action;
                if (!std::getline(std::cin, action) || action != "mount")
                    throw std::runtime_error("Mount startup cancelled");
            }
        } else {
            if (identity != expected || (!initial.empty() && requested != remote.remote_root()))
                throw std::runtime_error("Mount destination changed during reconnect");
            for (const auto &[id, path] : scopes)
                if (id != key && remote.change_scope(id, path) != path)
                    throw std::runtime_error("Mount scope changed during reconnect");
        }
        ssho::mount_lifetime lifetime{ready, managed, hostname};
        if (!initial.empty()) lifetime.scopes = &scopes;
        lifetime.mirror = mirror_mount(args, point.empty());
        return serve(remote, point, lifetime);
    }, stopped);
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
