#include "profile.hpp"
#include "ssh_client.hpp"
#include <cxxopts.hpp>
#include "ssh_channel_stream.hpp"
#include <format>
#include <algorithm>
#include <fcntl.h>
#include "stdio_stream.hpp"
#include <iostream>
#include <spdlog/sinks/stdout_color_sinks.h>
#include <spdlog/spdlog.h>
using namespace ssho;
#include "mount_client.hpp"
#include "mount_protocol.hpp"
#include "mount_loop.hpp"
#ifdef _WIN32
#include "windows/registration_input.hpp"
#endif

void ssho::mount_lifetime::announce(mount_client &remote) {
    if (ready)
        return;
    if (!scopes) {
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
        const auto left = std::chrono::ceil<ms>(check - steady_clock::now());
        if (left > 0ms && loop.pipes.wait(stop, int(left.count()))) {
            if (!scopes || stop.stop_requested()) return;
            str line;
            if (!loop.pipes.scope_line(line)) return;
            // One request at a time. An empty path releases this grant.
            if (line.size() < 8 || line.size() > 8 + max_root)
                throw std::runtime_error("Invalid mount control message");
            const auto key = line.substr(0, 8);
            const auto path = line.substr(8);
            opt<str> resolved;
            if (!path.empty()) resolved = remote.attach(key, path);
            else if (remote.detach(key)) resolved.emplace();
            if (!resolved) {
                std::cout << "error" << std::endl;
            } else {
                if (path.empty()) scopes->erase(key);
                else scopes->emplace(key, *resolved);
                std::cout << "ok " << *resolved << std::endl;
            }
        }
        if (!stop.stop_requested() && steady_clock::now() >= check) {
            if (!remote.connected()) {
                disconnected = true;
                return;
            }
            check = steady_clock::now() + 10s;
        }
    }
}

namespace {
int run_mount(int argc, char **argv) {
    cxxopts::Options options("ssho-mount", "RPC mount");
    options.add_options()("h,help", "Show help")
        ("task-id", "First task on an automatic volume", cxxopts::value<std::string>())
        ("remote-root", "RPC directory (relative paths and ~ start at login home)", cxxopts::value<std::string>());
    options.add_options()("read-only", "Disable remote changes (default allows writes and deletion)");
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
            throw std::invalid_argument(std::format("Duplicate --{}", arg.key()));
    }
    auto required = [&](const std::string &name) {
        if (!args.count(name) || args[name].as<std::string>().empty())
            throw std::invalid_argument(std::format("Missing --{}", name));
        return args[name].as<std::string>();
    };
    worker_profile summary("ssho-mount");
    const bool writable = !args["read-only"].as<bool>();
    auto serve = [&](mount_client &remote, mount_lifetime &lifetime) {
        int rc = serve_mount(remote, lifetime);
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
        csio::io_context context{1};
        mount_loop loop(context, mount_loop::mode::rpc, control);
        mount_client remote(loop);
        bool ready = false;
        mount_lifetime lifetime{loop, ready, remote.remote_hostname()};
        const int rc = serve(remote, lifetime);
        return remote.connected() ? rc : transport_lost;
    }
#ifdef _WIN32
    windows::mount_input();
#endif
    ssh_options client;
    parse_ssh(client, args);
    auto initial = required("task-id");
    if (initial.size() != 8)
        throw std::invalid_argument("Invalid task ID");
    std::map<str, str> scopes{{initial, required("remote-root")}};
    // Queued commands during reconnect must not be treated as EOF.
    auto stopped = [] { return stream_stopped(); };
    std::string identity;
    return with_ssh(client, "ssho-export", [&](auto &context, auto &channel, bool &ready) {
        if (ready && stopped())
            return 0;
        const auto &[key, requested] = *scopes.begin();
        mount_loop loop(context, mount_loop::mode::scopes);
        ssho::mount_client remote(loop, channel, requested, writable, key);
        const auto &hostname = remote.remote_hostname();
        const auto peer = std::format("prepare {} {} {}\n{}", hostname,
            channel.remote_endpoint().address().to_string(),
            remote.uses_windows_paths() ? "windows" : "unix", remote.remote_home());
        const auto description = std::format("{}\n{}", peer, remote.remote_root());
        if (!ready) {
            identity = peer;
            scopes.at(key) = remote.remote_root();
            std::cout << description << std::endl;
            std::string action;
            if (!std::getline(std::cin, action) || action != "mount")
                throw std::runtime_error("Mount startup cancelled");
        } else {
            if (identity != peer || requested != remote.remote_root())
                throw std::runtime_error("Mount destination changed during reconnect");
            for (const auto &[id, path] : scopes)
                if (id != key && remote.attach(id, path) != path)
                    throw std::runtime_error("Mount scope changed during reconnect");
        }
        ssho::mount_lifetime lifetime{loop, ready, hostname};
        lifetime.scopes = &scopes;
        return serve(remote, lifetime);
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
