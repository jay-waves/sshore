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

#include <libssh2.h>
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

void verify_host_key(LIBSSH2_SESSION *session, const ssh_options &client) {
    if (!client.pin.empty()) {
        const auto *hash = libssh2_hostkey_hash(session, LIBSSH2_HOSTKEY_HASH_SHA256);
        if (!hash)
            throw std::runtime_error("SSH host key unavailable");
        constexpr std::string_view hex = "0123456789abcdef";
        if (client.pin.size() != 64 || client.pin.find_first_not_of(hex) != std::string::npos)
            throw std::runtime_error("Invalid --host-key-sha256");
        for (size_t i = 0; i < 32; ++i) {
            const auto byte = static_cast<unsigned char>(hash[i]);
            if (client.pin[2 * i] != hex[byte >> 4] || client.pin[2 * i + 1] != hex[byte & 15])
                throw std::runtime_error("SSH host key mismatch");
        }
        return;
    }

    size_t key_size = 0;
    int key_type = 0;
    const char *key = libssh2_session_hostkey(session, &key_size, &key_type);
    (void)key_type;
    if (!key)
        throw std::runtime_error("SSH host key unavailable");
    std::unique_ptr<LIBSSH2_KNOWNHOSTS, decltype(&libssh2_knownhost_free)> hosts(
        libssh2_knownhost_init(session), libssh2_knownhost_free);
    if (!hosts)
        throw std::runtime_error("Cannot initialize SSH known hosts");
    bool loaded = false;
    for (const auto &path : client.known_hosts) {
        if (!std::filesystem::exists(path))
            continue;
        if (libssh2_knownhost_readfile(hosts.get(), path.c_str(), LIBSSH2_KNOWNHOST_FILE_OPENSSH) <
            0)
            throw std::runtime_error("Cannot read SSH known hosts file " + path);
        loaded = true;
    }
    if (!loaded)
        throw std::runtime_error("No readable SSH known hosts file");
    const auto &host = client.host_key_alias.empty() ? client.host : client.host_key_alias;
    const int result = libssh2_knownhost_checkp(
        hosts.get(), host.c_str(), std::stoi(client.port), key, key_size,
        LIBSSH2_KNOWNHOST_TYPE_PLAIN | LIBSSH2_KNOWNHOST_KEYENC_RAW, nullptr);
    if (result == LIBSSH2_KNOWNHOST_CHECK_MISMATCH)
        throw std::runtime_error("SSH host key mismatch");
    if (result != LIBSSH2_KNOWNHOST_CHECK_MATCH)
        throw std::runtime_error("SSH host key is not trusted by known_hosts");
}

template<class Handler>
int with_ssh(const ssh_options &client, Handler handler) {
    if (libssh2_init(0))
        throw std::runtime_error("libssh2 initialization failed");
    struct library {
        ~library() {
            libssh2_exit();
        }
    } library;
    csio::io_context context{1};
    csio::tcp_socket socket(context);
    if (execute(context, dial(context, socket, client.host, client.port)))
        return 1;

    std::unique_ptr<LIBSSH2_SESSION, decltype(&libssh2_session_free)> session(
        libssh2_session_init(), libssh2_session_free);
    if (!session || libssh2_session_handshake(
                        session.get(), static_cast<libssh2_socket_t>(socket.native_handle())))
        throw std::runtime_error("SSH handshake failed");
    verify_host_key(session.get(), client);

    std::string secret;
    if (!std::getline(std::cin, secret))
        throw std::runtime_error("Missing password or passphrase on stdin");
    int auth = LIBSSH2_ERROR_AUTHENTICATION_FAILED;
    if (!client.identities.empty()) {
        for (const auto &identity : client.identities) {
            auth = libssh2_userauth_publickey_fromfile_ex(
                session.get(), client.user.c_str(), static_cast<unsigned>(client.user.size()),
                nullptr, identity.c_str(), secret.c_str());
            if (auth == 0)
                break;
        }
    } else {
        auth = libssh2_userauth_password(session.get(), client.user.c_str(), secret.c_str());
    }
    clear_secret(secret);
    if (auth)
        throw std::runtime_error("SSH authentication failed");

    return handler(context, socket, session.get());
}
} // namespace
