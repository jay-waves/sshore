#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "ssh_client.hpp"
#include <libssh/libssh.h>
#include <algorithm>
#include <memory>
#include <system_error>
#include <boost/corosio/native/native_socket_option.hpp>
#include <charconv>
#include <chrono>
#include <filesystem>
#include <iostream>
#include <thread>
#include <type_traits>
#include <boost/capy/ex/run_async.hpp>
#include <boost/corosio/connect.hpp>
#include <boost/corosio/resolver.hpp>
#include <spdlog/sinks/stdout_color_sinks.h>
#include <spdlog/spdlog.h>
#ifdef _WIN32
#include <winsock2.h>
#include <ws2tcpip.h>
#else
#include <arpa/inet.h>
#include <unistd.h>
#include <netinet/tcp.h>
#endif
namespace ssho {
namespace {
using ssh_key_ptr = std::unique_ptr<ssh_key_struct, decltype([](ssh_key key) { ssh_key_free(key); })>;

void free_hash(unsigned char *hash) noexcept {
    ssh_clean_pubkey_hash(&hash);
}

// Corosio owns the socket passed through SSH_OPTIONS_FD.
void close_session(ssh_session session) noexcept {
    ssh_disconnect(session);
    ssh_free(session);
}
}

void initialize_network() {
#ifdef _WIN32
    static const int status = [] {
        WSADATA data{};
        return WSAStartup(MAKEWORD(2, 2), &data);
    }();
    if (status)
        throw std::runtime_error("winsock initialization failed");
#endif
}

bool parse_port(std::string_view text, u16 *port) {
    unsigned value = 0;
    const auto [end, error] = std::from_chars(text.data(), text.data() + text.size(), value);
    if (error != std::errc{} || end != text.data() + text.size() || value == 0 || value > 65535) {
        return false;
    }
    *port = static_cast<u16>(value);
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


void add_ssh_options(cxxopts::Options &options) {
    options.add_options("client")("no-reconnect", "Exit on SSH transport loss")(
        "ssh-host", "Resolved SSH host", cxxopts::value<std::string>())(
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

void parse_ssh(ssh_options &client, const cxxopts::ParseResult &args) {
    auto required = [&](const char *name) -> str {
        if (!args.count(name) || args[name].as<str>().empty())
            throw std::invalid_argument(str("Missing --") + name);
        return args[name].as<str>();
    };
    u16 port{};
    const auto port_text = required("ssh-port");
    if (!parse_port(port_text, &port))
        throw std::invalid_argument("Invalid --ssh-port");
    if (!args["secret-stdin"].as<bool>())
        throw std::invalid_argument("Expected --secret-stdin");
    client.reconnect = !args["no-reconnect"].as<bool>();
    client.host = required("ssh-host");
    client.port = std::to_string(port);
    client.user = required("user");
    if (args.count("host-key-sha256"))
        client.pin = args["host-key-sha256"].as<str>();
    if (args.count("host-key-alias"))
        client.host_key_alias = args["host-key-alias"].as<str>();
    if (args.count("known-hosts"))
        client.known_hosts = args["known-hosts"].as<vec<str>>();
    const auto auth = required("auth");
    if (auth == "publickey") {
        if (!args.count("identity-file"))
            throw std::invalid_argument("publickey auth requires --identity-file");
        client.identities = args["identity-file"].as<vec<str>>();
    } else if (auth != "password" || args.count("identity-file"))
        throw std::invalid_argument("Invalid --auth or --identity-file");
}

static void clear_secret(std::string &secret) noexcept {
    volatile char *data = secret.data();
    for (size_t i = 0; i < secret.size(); ++i)
        data[i] = 0;
}

static void set_option(ssh_session session, ssh_options_e option, const void *value) {
    if (ssh_options_set(session, option, value) != SSH_OK)
        throw std::runtime_error(ssh_get_error(session));
}

ssh_key_ptr server_key(ssh_session session) {
    ssh_key_ptr key;
    if (ssh_get_server_publickey(session, std::out_ptr(key)) != SSH_OK)
        throw std::runtime_error("SSH host key unavailable");
    return key;
}

void verify_host_key(ssh_session session, ssh_key key, const ssh_options &client) {
    if (!client.pin.empty()) {
        std::unique_ptr<unsigned char, decltype(&free_hash)> digest(nullptr, free_hash);
        size_t length{};
        if (ssh_get_publickey_hash(key, SSH_PUBLICKEY_HASH_SHA256, std::out_ptr(digest), &length) != SSH_OK)
            throw std::runtime_error("Cannot hash SSH host key");
        const auto hash = digest.get();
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

// Never retry local setup failures, trust failures, or rejected credentials.
void enable_keepalive(csio::tcp_socket &socket) {
    using namespace csio::native_socket_option;
    auto set = [&](auto option) {
        if (auto error = socket.set_option(option))
            throw std::system_error(error, "Cannot configure SSH TCP keepalive");
    };
    set(keep_alive{true});
    set(integer<IPPROTO_TCP, TCP_KEEPIDLE>{15});
    set(integer<IPPROTO_TCP, TCP_KEEPINTVL>{5});
    set(integer<IPPROTO_TCP, TCP_KEEPCNT>{3});
}

struct ssh_credentials {
    str secret;
    ssh_key_ptr key;
    ssh_key_ptr peer;

    ~ssh_credentials() { clear_secret(secret); }

    void authenticate(ssh_session session, const ssh_options &client) {
        auto current = server_key(session);
        verify_host_key(session, current.get(), client);
        if (peer && ssh_key_cmp(peer.get(), current.get(), SSH_KEY_CMP_PUBLIC))
            throw std::runtime_error("SSH host key changed during reconnect");
        if (!peer) {
            peer = std::move(current);
            if (!std::getline(std::cin, secret) || secret.find('\0') != secret.npos)
                throw std::runtime_error("Expected one SSH secret on stdin");
        }
        int auth = SSH_AUTH_DENIED;
        if (client.identities.empty())
            auth = ssh_userauth_password(session, nullptr, secret.c_str());
        else if (key)
            auth = ssh_userauth_publickey(session, nullptr, key.get());
        else {
            for (const auto &identity : client.identities) {
                ssh_key_ptr candidate;
                if (ssh_pki_import_privkey_file(identity.c_str(), secret.c_str(), nullptr, nullptr,
                                                std::out_ptr(candidate)) != SSH_OK)
                    continue;
                auth = ssh_userauth_publickey(session, nullptr, candidate.get());
                if (auth == SSH_AUTH_SUCCESS) {
                    key = std::move(candidate);
                    break;
                }
            }
        }
        if (key || !client.reconnect)
            clear_secret(secret);
        if (!client.reconnect)
            key.reset();
        if (auth != SSH_AUTH_SUCCESS)
            throw std::runtime_error("SSH authentication failed");
    }
};

int ssh_attempt(const ssh_options &client, ssh_credentials &credentials,
                const ssh_handler &handler, bool &ready) {
    csio::io_context context{1};
    csio::tcp_socket socket(context);
    if (run(context, dial(context, socket, client.host, client.port)))
        return transport_lost;

    std::unique_ptr<ssh_session_struct, decltype(&close_session)> owner(ssh_new(), close_session);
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
    enable_keepalive(socket);
    if (ssh_connect(session) != SSH_OK) {
        spdlog::error("SSH handshake failed: {}", ssh_get_error(session));
        return transport_lost;
    }

    credentials.authenticate(session, client);
    return handler(context, socket, session, ready);
}

int with_ssh(const ssh_options &client, ssh_handler handler, bool (*stopped)()) {
    using namespace std::chrono_literals;
    if (ssh_init() != SSH_OK)
        throw std::runtime_error("libssh initialization failed");
    struct library {
        ~library() { ssh_finalize(); }
    } library;
    ssh_credentials credentials;
    bool ready = false;
    auto delay = 1s;
    for (;;) {
        const auto start = std::chrono::steady_clock::now();
        const int result = ssh_attempt(client, credentials, handler, ready);
        if (result != transport_lost)
            return result;
        if (!ready || !client.reconnect)
            return 1;
        if (std::chrono::steady_clock::now() - start >= 1min)
            delay = 1s;
        spdlog::warn("SSH disconnected, reconnecting in {}s", delay.count());
        const auto until = std::chrono::steady_clock::now() + delay;
        do {
            if (stopped && stopped())
                return 0;
            std::this_thread::sleep_for(100ms);
        } while (std::chrono::steady_clock::now() < until);
        delay = std::min(30s, delay * 2);
    }
}

}
