#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "ssh_client.hpp"
#include "byte_order.hpp"
#include <wolfssh/ssh.h>
#include <wolfssl/wolfcrypt/hash.h>
#include <wolfssl/wolfcrypt/coding.h>
#include <algorithm>
#include <memory>
#include <system_error>
#include <boost/corosio/native/native_socket_option.hpp>
#include <charconv>
#include <chrono>
#include <ranges>
#include <iostream>
#include <thread>
#include <boost/corosio/connect.hpp>
#include <boost/corosio/resolver.hpp>
#include <spdlog/spdlog.h>
#ifdef _WIN32
#include <winsock2.h>
#include <ws2tcpip.h>
#else
#include <arpa/inet.h>
#include <unistd.h>
#include <fcntl.h>
#include <poll.h>
#include <netinet/tcp.h>
#endif
namespace ssho {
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
        "host-key-sha256", "Trusted SHA-256 fingerprint (repeatable)", cxxopts::value<vec<str>>())(
        "host-key-algorithms", "Trusted host key algorithms", cxxopts::value<str>())(
        "auth", "password or publickey", cxxopts::value<str>())(
        "secret-stdin", "Read password or encoded identities from stdin");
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
    if (!args.count("host-key-sha256"))
        throw std::invalid_argument("Missing SSH host key");
    if (args.count("host-key-algorithms")) client.algorithms = required("host-key-algorithms");
    client.pins = args["host-key-sha256"].as<vec<str>>();
    const auto auth = required("auth");
    client.publickey = auth == "publickey";
    if (!client.publickey && auth != "password")
        throw std::invalid_argument("Invalid --auth");
}

static void clear_secret(std::string &secret) noexcept {
    volatile char *data = secret.data();
    for (size_t i = 0; i < secret.size(); ++i)
        data[i] = 0;
}

void configure_ssh_socket(csio::tcp_socket &socket) {
    using namespace csio::native_socket_option;
    auto set = [&](auto option) {
        if (auto error = socket.set_option(option))
            throw std::system_error(error, "Cannot configure SSH TCP socket");
    };
    // Small channel writes must not wait for a delayed ACK of the preceding frame.
    set(no_delay{true});
    set(keep_alive{true});
    set(integer<IPPROTO_TCP, TCP_KEEPIDLE>{15});
    set(integer<IPPROTO_TCP, TCP_KEEPINTVL>{5});
    set(integer<IPPROTO_TCP, TCP_KEEPCNT>{3});
}

namespace {
const byte *bytes(str_view text) { return reinterpret_cast<const byte *>(text.data()); }

str_view field(str_view &data) {
    if (data.size() < 4) throw std::invalid_argument("Invalid SSH identity");
    const auto n = load_uint<u32>(data.data());
    data.remove_prefix(4);
    if (n > data.size()) throw std::invalid_argument("Truncated SSH identity");
    auto value = data.substr(0, n);
    data.remove_prefix(n);
    return value;
}

struct ssh_credentials {
    const ssh_options &options;
    str secret;
    vec<str> keys;
    str_view peer;
    usize identity{};
    bool offered{}, rejected{};

    explicit ssh_credentials(const ssh_options &client) : options(client) {}

    void load() {
        if (!std::getline(std::cin, secret) || secret.contains('\0'))
            throw std::runtime_error("Expected one SSH secret on stdin");
        if (!options.publickey) return;
        for (auto part : secret | std::views::split(' ')) {
            str_view encoded(part);
            word32 size = word32(encoded.size());
            auto &raw = keys.emplace_back(size, 0);
            if (Base64_Decode(bytes(encoded), size, reinterpret_cast<byte *>(raw.data()), &size))
                throw std::invalid_argument("Invalid SSH identity");
            raw.resize(size);
        }
        clear_secret(secret);
    }

    ~ssh_credentials() { clear(); }

    void clear() {
        clear_secret(secret);
        for (auto &key : keys) clear_secret(key);
    }

    static int verify(const byte *key, word32 size, void *ctx) noexcept {
        auto &self = *static_cast<ssh_credentials *>(ctx);
        arr<byte, 32> digest;
        if (wc_Sha256Hash(key, size, digest.data())) return -1;
        constexpr str_view hex = "0123456789abcdef";
        arr<char, 64> pin;
        for (usize i = 0; i < digest.size(); ++i) {
            pin[2*i] = hex[digest[i] >> 4];
            pin[2*i+1] = hex[digest[i] & 15];
        }
        const str_view value(pin.data(), pin.size());
        if (!self.peer.empty()) return self.peer == value ? 0 : -1;
        for (const auto &trusted : self.options.pins)
            if (trusted == value) {
                self.peer = trusted;
                return 0;
            }
        return -1;
    }

    static int auth(byte type, WS_UserAuthData *data, void *ctx) noexcept try {
        auto &self = *static_cast<ssh_credentials *>(ctx);
        if (self.peer.empty()) return WOLFSSH_USERAUTH_FAILURE;
        if (self.offered) {
            self.rejected = true;
            return WOLFSSH_USERAUTH_FAILURE;
        }
        if (!self.options.publickey) {
            if (type != WOLFSSH_USERAUTH_PASSWORD) return WOLFSSH_USERAUTH_FAILURE;
            data->sf.password.password = bytes(self.secret);
            data->sf.password.passwordSz = word32(self.secret.size());
        } else {
            if (type != WOLFSSH_USERAUTH_PUBLICKEY || self.keys.empty())
                return WOLFSSH_USERAUTH_FAILURE;
            // The launcher supplies an unlocked openssh-key-v1 container.
            const auto &key = self.keys[self.identity];
            str_view fields(key);
            if (!fields.starts_with(str_view("openssh-key-v1\0", 15))) return WOLFSSH_USERAUTH_FAILURE;
            fields.remove_prefix(15);
            if (field(fields) != "none" || field(fields) != "none" || !field(fields).empty() ||
                fields.size() < 4 || load_uint<u32>(fields.data()) != 1) return WOLFSSH_USERAUTH_FAILURE;
            fields.remove_prefix(4);
            auto pub = field(fields);
            auto &pk = data->sf.publicKey;
            pk.publicKey = bytes(pub);
            pk.publicKeySz = word32(pub.size());
            auto algorithm = field(pub);
            pk.publicKeyType = bytes(algorithm);
            pk.publicKeyTypeSz = word32(algorithm.size());
            pk.privateKey = bytes(key);
            pk.privateKeySz = word32(key.size());
        }
        self.offered = true;
        return WOLFSSH_USERAUTH_SUCCESS;
    } catch (...) { return WOLFSSH_USERAUTH_FAILURE; }
};
} // namespace

bool wait_ssh(ssh_session session, bool write, int timeout) {
#ifdef _WIN32
    WSAPOLLFD p{wolfSSH_get_fd(session), short(write ? POLLOUT : POLLIN), 0};
    return WSAPoll(&p, 1, timeout) > 0;
#else
    pollfd p{wolfSSH_get_fd(session), short(write ? POLLOUT : POLLIN), 0};
    int rc;
    do { rc = poll(&p, 1, timeout); } while (rc < 0 && errno == EINTR);
    return rc > 0;
#endif
}

static constexpr int next_identity = -1001;

static int ssh_attempt(WOLFSSH_CTX *ctx, ssh_credentials &credentials, const str &command,
                       const ssh_handler &handler, bool &ready) {
    const auto &client = credentials.options;
    csio::io_context context{1};
    csio::tcp_socket socket(context);
    if (run(context, dial(context, socket, client.host, client.port))) return transport_lost;
    configure_ssh_socket(socket);
    const auto fd = static_cast<WS_SOCKET_T>(socket.native_handle());
#ifdef _WIN32
    u_long mode = 1;
    if (ioctlsocket(fd, FIONBIO, &mode)) return transport_lost;
#else
    if (fcntl(fd, F_SETFL, fcntl(fd, F_GETFL) | O_NONBLOCK) < 0) return transport_lost;
#endif
    box<WOLFSSH, decltype(&wolfSSH_free)> owner(wolfSSH_new(ctx), wolfSSH_free);
    auto ssh = owner.get();
    if (!ssh) throw std::runtime_error("Cannot initialize wolfSSH session");
    if ((!client.algorithms.empty() && wolfSSH_SetAlgoListKey(ssh, client.algorithms.c_str())) ||
        wolfSSH_set_fd(ssh, fd) || wolfSSH_SetUsername(ssh, client.user.c_str()) ||
        wolfSSH_SetChannelType(ssh, WOLFSSH_SESSION_EXEC, const_cast<byte *>(bytes(command)), word32(command.size())))
        throw std::runtime_error("Cannot configure SSH session");
    wolfSSH_SetExitStatus(ssh, 1);
    credentials.offered = credentials.rejected = false;
    wolfSSH_SetPublicKeyCheckCtx(ssh, &credentials);
    wolfSSH_SetUserAuthCtx(ssh, &credentials);
    const auto deadline = steady_clock::now() + ms(30000);
    while (wolfSSH_connect(ssh) != WS_SUCCESS) {
        const int err = wolfSSH_get_error(ssh);
        if (err == WS_SOCKET_ERROR_E || err == WS_DISCONNECT) return transport_lost;
        if (err == WS_PUBKEY_REJECTED_E) throw std::runtime_error("SSH host key mismatch");
        if (credentials.rejected || err == WS_USER_AUTH_E) {
            // wolfSSH signs once per session. Only advance before exec.
            if (credentials.rejected && credentials.identity + 1 < credentials.keys.size()) {
                ++credentials.identity;
                return next_identity;
            }
            throw std::runtime_error("SSH authentication failed");
        }
        if (err != WS_WANT_READ && err != WS_WANT_WRITE)
            throw std::runtime_error(str("SSH connection failed: ") + wolfSSH_get_error_name(ssh));
        const auto left = std::chrono::ceil<ms>(deadline - steady_clock::now()).count();
        if (left <= 0 || !wait_ssh(ssh, err == WS_WANT_WRITE, int(left))) return transport_lost;
    }
    if (!client.reconnect) credentials.clear();
    ssh_channel_stream channel(socket, ssh);
    return handler(context, channel, ready);
}

int with_ssh(const ssh_options &client, const str &command, ssh_handler handler, bool (*stopped)()) {
    using namespace std::chrono_literals;
    if (wolfSSH_Init()) throw std::runtime_error("wolfSSH initialization failed");
    struct library { ~library() { wolfSSH_Cleanup(); } } library;
    box<WOLFSSH_CTX, decltype(&wolfSSH_CTX_free)> ctx(wolfSSH_CTX_new(WOLFSSH_ENDPOINT_CLIENT, nullptr), wolfSSH_CTX_free);
    if (!ctx || wolfSSH_CTX_SetWindowPacketSize(ctx.get(), WINDOW_SZ_UPPER_BOUND, 32768))
        throw std::runtime_error("Cannot initialize SSH client");
    wolfSSH_CTX_SetPublicKeyCheck(ctx.get(), ssh_credentials::verify);
    wolfSSH_SetUserAuth(ctx.get(), ssh_credentials::auth);
    ssh_credentials credentials(client);
    credentials.load();
    bool ready = false;
    auto delay = 1s;
    for (;;) {
        const auto start = std::chrono::steady_clock::now();
        const int result = ssh_attempt(ctx.get(), credentials, command, handler, ready);
        if (result == next_identity) continue;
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
