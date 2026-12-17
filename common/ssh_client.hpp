#pragma once
#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#ifdef _WIN32
#include <winsock2.h>
#include <ws2tcpip.h>
#else
#include <arpa/inet.h>
#include <unistd.h>
#endif

#include <libssh/libssh.h>
#include <boost/corosio/tcp_socket.hpp>
#include <algorithm>
#include <boost/corosio/connect.hpp>
#include <boost/corosio/resolver.hpp>
#include <memory>
#include <spdlog/sinks/stdout_color_sinks.h>

#include <boost/capy/ex/run_async.hpp>
#include <boost/corosio/io_context.hpp>
#include <cxxopts.hpp>
#include <spdlog/spdlog.h>

#include "coroutines.hpp"
#include <charconv>
#include <cstdint>
#include <cstring>
#include <exception>
#include <filesystem>
#include <iostream>
#include <string>
#include <string_view>
#include <type_traits>

namespace capy = ssho::capy;
namespace csio = ssho::csio;
using ssho::results;
using ssho::task;

namespace {

struct winsock final {
#ifdef _WIN32
    winsock() {
        ok = WSAStartup(MAKEWORD(2, 2), &data) == 0;
    }
    ~winsock() {
        if (ok)
            WSACleanup();
    }

    WSADATA data{};
#else
    winsock() = default;
    ~winsock() = default;
#endif
    bool ok = false;
};

bool parse_port(std::string_view text, uint16_t *port) {
    unsigned value = 0;
    const auto [end, error] = std::from_chars(text.data(), text.data() + text.size(), value);
    if (error != std::errc{} || end != text.data() + text.size() || value == 0 || value > 65535) {
        return false;
    }
    *port = static_cast<uint16_t>(value);
    return true;
}

task<results<>> dial(csio::io_context &context, csio::tcp_socket &socket, std::string host,
                     std::string port) {
    csio::resolver resolver(context);
    auto [error, endpoints] = co_await resolver.resolve(host, port);
    if (error)
        co_return {error};
    auto [connect_error, endpoint] = co_await csio::connect(socket, endpoints);
    co_return {connect_error};
}

template <class Task> int execute(csio::io_context &context, Task task) {
    int status = 0;
    capy::run_async(context.get_executor(), [&](auto result) noexcept {
        if constexpr (std::is_same_v<decltype(result), std::exception_ptr>) {
            if (result) {
                spdlog::error("SSH operation raised an exception");
                status = 1;
            }
        } else if (auto error = std::get<0>(result)) {
            spdlog::error("SSH operation failed: {}", error.message());
            status = 1;
        }
    })(std::move(task));
    context.run();
    context.restart();
    return status;
}

struct ssh_options {
    ssho::str host, port, user, pin, host_key_alias;
    ssho::vec<ssho::str> identities, known_hosts;
};

void add_ssh_options(cxxopts::Options &options) {
    options.add_options("client")("ssh-host", "Resolved SSH host", cxxopts::value<std::string>())(
        "ssh-port", "Explicit SSH port",
        cxxopts::value<std::string>())("user", "SSH username", cxxopts::value<std::string>())(
        "host-key-sha256", "64 lowercase hex digits", cxxopts::value<std::string>())(
        "host-key-alias", "SSH host key lookup name", cxxopts::value<std::string>())(
        "known-hosts", "SSH known_hosts file (repeatable)",
        cxxopts::value<ssho::vec<std::string>>())("auth", "password or publickey",
                                                  cxxopts::value<std::string>())(
        "identity-file", "Private key (repeatable)", cxxopts::value<ssho::vec<std::string>>())(
        "secret-stdin", "read one password or passphrase line");
}

template<class Required, class Port>
void parse_ssh(ssh_options &client, const cxxopts::ParseResult &args, Required required, Port port) {
    if (!args["secret-stdin"].as<bool>())
        throw std::invalid_argument("Expected --secret-stdin");
    client.host = required("ssh-host");
    client.port = std::to_string(port("ssh-port"));
    client.user = required("user");
    client.pin.clear();
    if (args.count("host-key-sha256"))
        client.pin = args["host-key-sha256"].as<std::string>();
    if (args.count("host-key-alias"))
        client.host_key_alias = args["host-key-alias"].as<std::string>();
    if (args.count("known-hosts"))
        client.known_hosts = args["known-hosts"].as<ssho::vec<std::string>>();
    auto auth = required("auth");
    if (auth == "publickey") {
        if (!args.count("identity-file"))
            throw std::invalid_argument("publickey auth requires --identity-file");
        client.identities = args["identity-file"].as<ssho::vec<std::string>>();
    } else if (auth != "password" || args.count("identity-file"))
        throw std::invalid_argument("Invalid --auth or --identity-file");
}

void clear_secret(std::string &secret) noexcept {
    volatile char *data = secret.data();
    for (size_t i = 0; i < secret.size(); ++i)
        data[i] = 0;
}

void set_option(ssh_session session, ssh_options_e option, const void *value) {
    if (ssh_options_set(session, option, value) != SSH_OK)
        throw std::runtime_error(ssh_get_error(session));
}

using key_ptr = std::unique_ptr<ssh_key_struct, decltype(&ssh_key_free)>;

void verify_host_key(ssh_session session, const ssh_options &client) {
    if (!client.pin.empty()) {
        ssh_key raw{};
        if (ssh_get_server_publickey(session, &raw) != SSH_OK)
            throw std::runtime_error("SSH host key unavailable");
        key_ptr key(raw, ssh_key_free);
        unsigned char *hash{};
        size_t length{};
        if (ssh_get_publickey_hash(key.get(), SSH_PUBLICKEY_HASH_SHA256, &hash, &length) != SSH_OK)
            throw std::runtime_error("Cannot hash SSH host key");
        const auto cleanup = [](unsigned char *p) { ssh_clean_pubkey_hash(&p); };
        std::unique_ptr<unsigned char, decltype(cleanup)> digest(hash);
        constexpr std::string_view hex = "0123456789abcdef";
        if (length != 32 || client.pin.size() != 64)
            throw std::runtime_error("Invalid SHA256 fingerprint");
        for (size_t i = 0; i < length; ++i) {
            if (client.pin[2 * i] != hex[hash[i] >> 4] || client.pin[2 * i + 1] != hex[hash[i] & 15])
                throw std::runtime_error("SSH host key mismatch");
        }
        return;
    }

    for (const auto &path : client.known_hosts) {
        if (!std::filesystem::exists(path))
            continue;
        // Never trust an implicit system file outside the caller's list.
        set_option(session, SSH_OPTIONS_KNOWNHOSTS, path.c_str());
        set_option(session, SSH_OPTIONS_GLOBAL_KNOWNHOSTS, path.c_str());
        switch (ssh_session_is_known_server(session)) {
        case SSH_KNOWN_HOSTS_OK: return;
        case SSH_KNOWN_HOSTS_CHANGED: throw std::runtime_error("SSH host key mismatch");
        case SSH_KNOWN_HOSTS_ERROR: throw std::runtime_error("Cannot read " + path);
        default: break;
        }
    }
    throw std::runtime_error("SSH host key is not trusted by known_hosts");
}

template<class Handler>
int with_ssh(const ssh_options &client, Handler handler) {
    if (ssh_init() != SSH_OK)
        throw std::runtime_error("libssh initialization failed");
    struct library {
        ~library() { ssh_finalize(); }
    } library;
    csio::io_context context{1};
    csio::tcp_socket socket(context);
    if (execute(context, dial(context, socket, client.host, client.port)))
        return 1;

    // Disconnect before freeing on every exit, including host key rejection.
    // The descriptor passed via SSH_OPTIONS_FD belongs to Corosio.
    auto disconnect = [](ssh_session session) {
        ssh_disconnect(session);
        ssh_free(session);
    };
    std::unique_ptr<ssh_session_struct, decltype(disconnect)> owner(ssh_new());
    const auto session = owner.get();
    if (!session)
        throw std::bad_alloc();
    const auto &host = client.host_key_alias.empty() ? client.host : client.host_key_alias;
    const auto fd = static_cast<socket_t>(socket.native_handle());
    constexpr bool config = false;
    constexpr long timeout = 30;
    set_option(session, SSH_OPTIONS_PROCESS_CONFIG, &config);
    set_option(session, SSH_OPTIONS_HOST, host.c_str());
    set_option(session, SSH_OPTIONS_PORT_STR, client.port.c_str());
    set_option(session, SSH_OPTIONS_USER, client.user.c_str());
    set_option(session, SSH_OPTIONS_TIMEOUT, &timeout);
    set_option(session, SSH_OPTIONS_FD, &fd);
    if (ssh_connect(session) != SSH_OK)
        throw std::runtime_error(ssh_get_error(session));
    verify_host_key(session, client);

    std::string secret;
    if (!std::getline(std::cin, secret))
        throw std::runtime_error("Missing password or passphrase on stdin");
    int auth = SSH_AUTH_DENIED;
    if (client.identities.empty()) {
        auth = ssh_userauth_password(session, nullptr, secret.c_str());
    } else {
        for (const auto &identity : client.identities) {
            ssh_key raw{};
            if (ssh_pki_import_privkey_file(identity.c_str(), secret.c_str(), nullptr, nullptr,
                                            &raw) != SSH_OK)
                continue;
            key_ptr key(raw, ssh_key_free);
            auth = ssh_userauth_publickey(session, nullptr, key.get());
            if (auth == SSH_AUTH_SUCCESS)
                break;
        }
    }
    clear_secret(secret);
    if (auth != SSH_AUTH_SUCCESS)
        throw std::runtime_error("SSH authentication failed");
    return handler(context, socket, session);
}
} // namespace
