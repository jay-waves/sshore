#include "wire.hpp"
#include "session.hpp"
#include "ssh_client.hpp"

#include <libssh/callbacks.h>
#include <libssh/server.h>
#include <algorithm>
#include <array>
#include <list>
#include <stdexcept>
#include <iostream>
#ifndef _WIN32
#include <unistd.h>
#include "vsock.hpp"
#include "../posix/account_linux.hpp"
#include "process_tree.hpp"
#else
#include <filesystem>
#include <process.h>
#include <wil/stl.h>
#include <wil/win32_helpers.h>
#endif

using namespace ssho;

namespace pty {
namespace {
struct pane {
    ssh_channel_callbacks_struct callbacks{};
    channel_ptr channel;
    spawn_options options;
    box<session> child;
    bool service{};
    bool requested{}, started{}, input_closed{}, drained{};
    // A managed PTY merges terminal stderr into stdout. The negotiated SSH
    // extended stream carries length-prefixed snapshots, never terminal bytes.
    bool metadata{}, refresh{};
    str report;
    wait_result exit;
    std::array<std::byte, 16384> inbound{}, outbound{};
    std::span<const std::byte> input, output;

    pane(ssh_session ssh, const spawn_options &defaults)
        : channel(ssh_channel_new(ssh), ssh_channel_free), options(defaults) {
        ssh_callbacks_init(&callbacks);
        callbacks.userdata = this;
        callbacks.channel_pty_modes_function = [](ssh_session, ssh_channel, const unsigned char *modes,
                                                  size_t count, void *data) {
            auto &p = *static_cast<pane *>(data);
            if (!p.requested && count) p.options.modes.assign(modes, modes + count);
        };
        callbacks.channel_env_request_function = [](ssh_session, ssh_channel, const char *key,
                                                     const char *value, void *data) {
            auto &p = *static_cast<pane *>(data);
            if (p.service || p.started) return 1;
            str_view name(key);
            if (name == "SSHO_ID") p.options.task_id = value;
            else if (name == "SSHO_HOME") p.options.home = value;
            else if (name == "SSHO_DIRECTORY") p.options.directory = value;
            else if (name == "SSHO_EXECUTABLE") p.options.hosted_executable = value;
            else if (name == "SSHO_INFO" && str_view(value) == "1") p.metadata = true;
            else if (name == "SSHO_ARG") p.options.arguments.emplace_back(value);
            else if (name == "SSHO_NO_PROFILE") p.options.no_profile = true;
            else return 1;
            return 0;
        };
        callbacks.channel_pty_request_function = [](ssh_session, ssh_channel, const char *term,
                                                    int cols, int rows, int, int, void *data) -> int {
            auto &p = *static_cast<pane *>(data);
            if (p.service || p.requested || !size::valid(cols, rows)) return -1;
            p.options.term = term;
            p.options.initial_size = {static_cast<u16>(cols), static_cast<u16>(rows)};
            p.requested = true;
            return 0;
        };
        callbacks.channel_shell_request_function = [](ssh_session, ssh_channel, void *data) {
            return static_cast<pane *>(data)->start("");
        };
        callbacks.channel_exec_request_function = [](ssh_session, ssh_channel, const char *cmd, void *data) {
            return *cmd ? static_cast<pane *>(data)->start(cmd) : 1;
        };
        callbacks.channel_pty_window_change_function = [](ssh_session, ssh_channel, int cols, int rows,
                                                          int, int, void *data) {
            auto &p = *static_cast<pane *>(data);
            if (!p.requested || !size::valid(cols, rows)) return -1;
            size value{static_cast<u16>(cols), static_cast<u16>(rows)};
            p.options.initial_size = value;
            return !p.child || p.child->resize(value) ? 0 : -1;
        };
        callbacks.channel_signal_function = [](ssh_session, ssh_channel, const char *name, void *data) {
            auto &p = *static_cast<pane *>(data);
            if (p.metadata && str_view(name) == "INFO@sshore") p.refresh = true;
            else if (p.child) (void)p.child->signal(name);
        };
    }

    int start(const char *command) {
#ifndef _WIN32
        if (service) {
            if (started) return 1;
            if (str_view(command) == "ssho-shell") child = account_channel::shell();
            else if (str_view(command) == "ssho service") child = account_channel::service();
            else return 1;
            started = true;
            return child ? 0 : 1;
        }
#endif
        if (!requested || started) return 1;
        started = true;
        options.command = command;
        if (!prepare_directory(options)) return 1;
        auto created = start_local(options);
        if (!created) return 1;
        child = std::move(*created);
        refresh = metadata;
        return 0;
    }

    // One bounded transfer in each direction per pass.
    bool step() {
        auto ch = channel.get();
        if (ssh_channel_is_closed(ch)) return false;
        if (!child) return !started;
        if (refresh && report.empty()) {
            refresh = false;
            auto data = std::to_string(child->process_id()) + '\0' + child->shell_name +
                        '\0' + child->directory() + '\0' + child->foreground_name();
            if (data.size() > 65535) return false;
            report.push_back(static_cast<char>(data.size() >> 8));
            report.push_back(static_cast<char>(data.size()));
            report += data;
        }
        if (!report.empty()) {
            auto count = std::min<usize>(report.size(), ssh_channel_window_size(ch));
            if (!count) return true;
            int n = ssh_channel_write_stderr(ch, report.data(), static_cast<u32>(count));
            if (n == SSH_AGAIN) return true;
            if (n < 0) return false;
            report.erase(0, static_cast<usize>(n));
            if (!report.empty()) return true;
        }
        if (!exit.exited) {
            auto state = child->wait();
            if (!state) return false;
            exit = *state;
        }
        if (!exit.exited && !input_closed) {
            if (input.empty()) {
                int n = ssh_channel_read_nonblocking(ch, inbound.data(), inbound.size(), 0);
                if (n == SSH_ERROR) return false;
                if (n > 0) input = std::span(inbound).first(n);
            }
            if (!input.empty()) {
                auto n = child->write(input);
                if (!n) return false;
                input = input.subspan(*n);
            } else if (ssh_channel_is_eof(ch)) {
                auto closed = child->close_write();
                if (closed) input_closed = true;
                else if (closed.error() != std::errc::resource_unavailable_try_again) return false;
            }
        }
        if (!drained && output.empty()) {
            auto chunk = child->read(outbound);
            if (!chunk) return false;
            output = std::span(outbound).first(chunk->bytes);
            drained = chunk->eof;
        }
        if (!output.empty()) {
            auto count = std::min<usize>(output.size(), ssh_channel_window_size(ch));
            if (!count) return true;
            int n = ssh_channel_write(ch, output.data(), static_cast<u32>(count));
            if (n == SSH_AGAIN) return true;
            if (n < 0) return false;
            output = output.subspan(n);
        }
        if (!exit.exited || !drained || !output.empty()) return true;
        if (!exit.signal.empty())
            ssh_channel_request_send_exit_signal(ch, exit.signal.c_str(), 0, "", "");
        else if (exit.status)
            ssh_channel_request_send_exit_status(ch, *exit.status);
        ssh_channel_send_eof(ch);
        return false;
    }
};

struct connection {
    ssh_server_callbacks_struct callbacks{};
    spawn_options defaults;
    str_view user;
    ssh_key allowed;
    bool authenticated{}, service{};
    std::list<pane> panes;

    connection(str_view name, ssh_key key) : user(name), allowed(key) {
        ssh_callbacks_init(&callbacks);
        callbacks.userdata = this;
        callbacks.auth_pubkey_function = [](ssh_session, const char *user, ssh_key key,
                                            char signature, void *data) -> int {
            auto &c = *static_cast<connection *>(data);
            if (c.user != user || ssh_key_cmp(c.allowed, key, SSH_KEY_CMP_PUBLIC) != 0)
                return SSH_AUTH_DENIED;
            if (signature == SSH_PUBLICKEY_STATE_NONE) return SSH_AUTH_SUCCESS;
            if (signature != SSH_PUBLICKEY_STATE_VALID) return SSH_AUTH_DENIED;
            c.authenticated = true;
            return SSH_AUTH_SUCCESS;
        };
        callbacks.channel_open_request_session_function = [](ssh_session ssh, void *data) -> ssh_channel {
            auto &c = *static_cast<connection *>(data);
            if (!c.authenticated) return nullptr;
            auto &p = c.panes.emplace_back(ssh, c.defaults);
            p.service = c.service;
            if (!p.channel || ssh_set_channel_callbacks(p.channel.get(), &p.callbacks) != SSH_OK) {
                c.panes.pop_back();
                return nullptr;
            }
            return p.channel.get();
        };
#ifndef _WIN32
        callbacks.channel_open_request_direct_tcpip_function = [](
            ssh_session ssh, const char *host, int port, const char *, int, void *data) -> ssh_channel {
            auto &c = *static_cast<connection *>(data);
            if (!c.service || !c.authenticated || !host || str_view(host) != "127.0.0.1" ||
                port < 1 || port > 65535) return nullptr;
            auto child = account_channel::loopback(port);
            if (!child) return nullptr;
            auto &p = c.panes.emplace_back(ssh, c.defaults);
            if (!p.channel) {
                c.panes.pop_back();
                return nullptr;
            }
            p.child = std::move(child);
            p.started = true;
            return p.channel.get();
        };
#endif
    }
};
}

#ifndef _WIN32
// accept_host has authenticated both ends using the private launch pipe.
// Pin fresh SSH identities on this connection without exporting private keys.
void service_keys(socket_t fd, ssh_bind bind, ssh_key *client) {
    using key = box<ssh_key_struct, decltype(&ssh_key_free)>;
    key host(nullptr, ssh_key_free), pub(nullptr, ssh_key_free);
    if (ssh_pki_generate_key(SSH_KEYTYPE_ED25519, nullptr, std::out_ptr(host)) != SSH_OK ||
        ssh_pki_export_privkey_to_pubkey(host.get(), std::out_ptr(pub)) != SSH_OK ||
        ssh_bind_options_set(bind, SSH_BIND_OPTIONS_IMPORT_KEY, host.get()) != SSH_OK)
        throw std::runtime_error("cannot initialize WSL host key");
    host.release();
    box<char, decltype(&ssh_string_free_char)> text(nullptr, ssh_string_free_char);
    // Base64 of SSH's 51-byte ssh-ed25519 public key blob.
    std::array<char, 69> peer{};
    if (ssh_pki_export_pubkey_base64(pub.get(), std::out_ptr(text)) != SSH_OK ||
        str_view(text.get()).size() != 68 || send(fd, text.get(), 68, MSG_NOSIGNAL) != 68 ||
        recv(fd, peer.data(), 68, MSG_WAITALL) != 68 ||
        ssh_pki_import_pubkey_base64(peer.data(), SSH_KEYTYPE_ED25519, client) != SSH_OK)
        throw std::runtime_error("cannot exchange WSL worker keys");
}
#endif

int serve_socket(socket_t fd, const str &host_key, const str &client_key, const str &user,
                 const spawn_options &defaults, bool service) {
    if (ssh_init() != SSH_OK) throw std::runtime_error("SSH initialization failed");
    box<ssh_bind_struct, decltype(&ssh_bind_free)> bind(ssh_bind_new(), ssh_bind_free);
    box<ssh_session_struct, decltype(&ssh_free)> ssh(ssh_new(), ssh_free);
    bool config = false;
    if (!bind || !ssh ||
        ssh_bind_options_set(bind.get(), SSH_BIND_OPTIONS_PROCESS_CONFIG, &config) != SSH_OK)
        throw std::runtime_error("cannot configure SSH server");
    box<ssh_key_struct, decltype(&ssh_key_free)> allowed(nullptr, ssh_key_free);
#ifndef _WIN32
    if (service) {
        service_keys(fd, bind.get(), std::out_ptr(allowed));
    } else
#endif
    if (ssh_bind_options_set(bind.get(), SSH_BIND_OPTIONS_HOSTKEY, host_key.c_str()) != SSH_OK ||
        ssh_pki_import_pubkey_file(client_key.c_str(), std::out_ptr(allowed)) != SSH_OK)
        throw std::runtime_error("cannot load worker keys");
    if (ssh_options_set(ssh.get(), SSH_OPTIONS_FD, &fd) != SSH_OK ||
        ssh_bind_accept_fd(bind.get(), ssh.get(), fd) != SSH_OK)
        throw std::runtime_error("cannot accept SSH on worker socket");
    connection c(user, allowed.get());
    c.service = service;
    c.defaults = defaults;
    ssh_set_auth_methods(ssh.get(), SSH_AUTH_METHOD_PUBLICKEY);
    if (ssh_set_server_callbacks(ssh.get(), &c.callbacks) != SSH_OK ||
        ssh_handle_key_exchange(ssh.get()) != SSH_OK)
        throw std::runtime_error(ssh_get_error(ssh.get()));
    box<ssh_event_struct, decltype(&ssh_event_free)> event(ssh_event_new(), ssh_event_free);
    ssh_set_blocking(ssh.get(), 0);
    if (!event || ssh_event_add_session(event.get(), ssh.get()) != SSH_OK)
        throw std::runtime_error("cannot register SSH socket");
    while (ssh_is_connected(ssh.get())) {
        if (ssh_event_dopoll(event.get(), 5) == SSH_ERROR) break;
        c.panes.remove_if([](pane &p) {
            if (p.step()) return false;
            if (!ssh_channel_is_closed(p.channel.get())) ssh_channel_close(p.channel.get());
            return true;
        });
    }
    ssh_event_remove_session(event.get(), ssh.get());
    c.panes.clear();
    ssh_disconnect(ssh.get());
    return c.authenticated ? 0 : 1;
}
} // namespace pty

int main(int argc, char **argv) try {
    // SSH exec already authenticated the account. Hand the inherited pipes to
    // the daemon adapter without starting a second SSH server.
    if (argc == 1) {
#ifdef _WIN32
        auto client = std::filesystem::path(wil::GetModuleFileNameW<wstr>()).parent_path() / L"ssho.exe";
        auto status = _wspawnl(_P_WAIT, client.c_str(), L"ssho", L"daemon", L"shell-stdio", nullptr);
        if (status >= 0) return static_cast<int>(status);
#else
        execlp("ssho", "ssho", "daemon", "shell-stdio", nullptr);
#endif
        throw std::runtime_error("cannot start shell daemon adapter");
    }
    cxxopts::Options options("ssho-shell", "Open a managed shell on inherited stdio");
    options.add_options()
        ("stdio-ssh", "Serve a local PTY worker connection")
        ("host-key", "Worker private key", cxxopts::value<str>())
        ("authorized-key", "Allowed client public key", cxxopts::value<str>())
        ("user", "SSH account label", cxxopts::value<str>()->default_value("ssho"))
#ifndef _WIN32
        ("service", "Serve account SSH channels over authenticated VSOCK")
        ("vsock", "Accept one authenticated Hyper-V socket from the WSL launcher")
        ("no-login", "Skip login shell startup")
        ("no-profile", "Skip interactive startup files")
#endif
        ("help", "Show help");
    auto args = options.parse(argc, argv);
    if (args.count("help")) { std::cout << options.help(); return 0; }
    if (!args.unmatched().empty()) throw std::invalid_argument("unexpected argument");
#ifdef _WIN32
    if (!args.count("stdio-ssh")) throw std::invalid_argument("expected --stdio-ssh");
#else
    if (args.count("stdio-ssh") == args.count("vsock"))
        throw std::invalid_argument("expected --stdio-ssh or --vsock");
#endif
    initialize_network();
    pty::spawn_options defaults;
#ifndef _WIN32
    if (args.count("service")) {
        if (!args.count("vsock") || args.arguments().size() != 2)
            throw std::invalid_argument("use --service with --vsock");
        auto socket = vsock::accept_host();
        if (!socket) throw std::system_error(socket.error(), "accept WSL VSOCK");
        return pty::serve_socket(socket->value, {}, {}, "ssho", defaults, true);
    }
    auto parent = process_tree::delegated_cgroup();
    if (!parent) throw std::system_error(parent.error(), "ssho-shell needs a delegated cgroup v2 subtree");
    defaults.delegated_cgroup = std::move(*parent);
    defaults.no_login = args.count("no-login");
    defaults.no_profile = args.count("no-profile");
#endif
    auto host = args.count("host-key") ? args["host-key"].as<str>() : pty::key_path("ssho_host");
    auto client = args.count("authorized-key") ? args["authorized-key"].as<str>() : pty::key_path("ssho_client.pub");
    auto run = [&](socket_t fd) {
        return pty::serve_socket(fd, host, client, args["user"].as<str>(), defaults, false);
    };
#ifdef _WIN32
    return pty::over_pipes(GetStdHandle(STD_INPUT_HANDLE), GetStdHandle(STD_OUTPUT_HANDLE), run);
#else
    if (args.count("vsock")) {
        auto socket = vsock::accept_host();
        if (!socket) throw std::system_error(socket.error(), "accept WSL VSOCK");
        return run(socket->value);
    }
    int type{};
    socklen_t len = sizeof(type);
    if (getsockopt(STDIN_FILENO, SOL_SOCKET, SO_TYPE, &type, &len) == 0 && type == SOCK_STREAM)
        return run(STDIN_FILENO);
    return pty::over_pipes(STDIN_FILENO, STDOUT_FILENO, run);
#endif
} catch (const std::exception &e) {
    std::cerr << e.what() << '\n';
    return 1;
}
