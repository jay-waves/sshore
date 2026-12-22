#include "wire.hpp"
#include <array>
#include <stdexcept>

using namespace ssho;

namespace pty {
result<wait_result> channel_exit(ssh_channel channel) {
    // EOF only ends data. Let libssh receive a later exit request or peer close.
    auto ssh = ssh_channel_get_session(channel);
    uint32_t status{};
    char *signal{};
    const int blocking = ssh_is_blocking(ssh);
    ssh_set_blocking(ssh, 0);
    const int rc = ssh_channel_get_exit_state(channel, &status, &signal, nullptr);
    ssh_set_blocking(ssh, blocking);
    if (rc == SSH_ERROR) return unexpected_error(std::errc::io_error);
    if (rc == SSH_AGAIN) return wait_result{ssh_channel_is_closed(channel) != 0, {}};
    if (signal) {
        box<char, decltype(&ssh_string_free_char)> owned(signal, ssh_string_free_char);
        return wait_result{true, {}, owned.get()};
    }
    return wait_result{true, static_cast<int>(status)};
}

int connect_worker(socket_t fd, worker_auth auth, const str &identity, const str &peer,
                   const std::function<int(ssh_session)> &run) {
    if (ssh_init() != SSH_OK) throw std::runtime_error("SSH initialization failed");
    using key = box<ssh_key_struct, decltype(&ssh_key_free)>;
    key expected(nullptr, ssh_key_free), host(nullptr, ssh_key_free), user(nullptr, ssh_key_free);
    if (auth == worker_auth::vsock_service) {
        // The authenticated VSOCK service exchanges one-time Ed25519 keys.
        std::array<char, 69> remote{};
        key pub(nullptr, ssh_key_free);
        box<char, decltype(&ssh_string_free_char)> text(nullptr, ssh_string_free_char);
        for (int pos = 0; pos < 68;) {
            int n = recv(fd, remote.data() + pos, 68 - pos, 0);
            if (n <= 0) throw std::runtime_error("cannot receive WSL host key");
            pos += n;
        }
        if (ssh_pki_import_pubkey_base64(remote.data(), SSH_KEYTYPE_ED25519, std::out_ptr(expected)) != SSH_OK ||
            ssh_pki_generate_key(SSH_KEYTYPE_ED25519, 0, std::out_ptr(user)) != SSH_OK ||
            ssh_pki_export_privkey_to_pubkey(user.get(), std::out_ptr(pub)) != SSH_OK ||
            ssh_pki_export_pubkey_base64(pub.get(), std::out_ptr(text)) != SSH_OK ||
            str_view(text.get()).size() != 68)
            throw std::runtime_error("cannot exchange WSL service keys");
        for (int pos = 0; pos < 68;) {
            int n = send(fd, text.get() + pos, 68 - pos, 0);
            if (n <= 0) throw std::runtime_error("cannot send WSL client key");
            pos += n;
        }
    } else {
        if (ssh_pki_import_pubkey_file(peer.c_str(), std::out_ptr(expected)) != SSH_OK)
            throw std::runtime_error("cannot read pinned worker public key");
        if (ssh_pki_import_privkey_file(identity.c_str(), nullptr, nullptr, nullptr, std::out_ptr(user)) != SSH_OK)
            throw std::runtime_error("cannot read worker client identity");
    }
    auto cleanup = [](ssh_session ssh) { ssh_disconnect(ssh); ssh_free(ssh); };
    box<ssh_session_struct, decltype(cleanup)> client(ssh_new(), cleanup);
    auto ssh = client.get();
    constexpr bool config = false;
    constexpr long timeout = 30;
    if (!ssh || ssh_options_set(ssh, SSH_OPTIONS_PROCESS_CONFIG, &config) != SSH_OK ||
        ssh_options_set(ssh, SSH_OPTIONS_HOST, "ssho-shell") != SSH_OK ||
        ssh_options_set(ssh, SSH_OPTIONS_USER, "ssho") != SSH_OK ||
        ssh_options_set(ssh, SSH_OPTIONS_TIMEOUT, &timeout) != SSH_OK ||
        ssh_options_set(ssh, SSH_OPTIONS_FD, &fd) != SSH_OK || ssh_connect(ssh) != SSH_OK)
        throw std::runtime_error("worker SSH handshake failed");
    if (ssh_get_server_publickey(ssh, std::out_ptr(host)) != SSH_OK)
        throw std::runtime_error("worker supplied no host key");
    if (ssh_key_cmp(expected.get(), host.get(), SSH_KEY_CMP_PUBLIC))
        throw std::runtime_error("worker host key mismatch");
    if (ssh_userauth_publickey(ssh, nullptr, user.get()) != SSH_AUTH_SUCCESS)
        throw std::runtime_error("worker authentication failed");
    return run(ssh);
}
} // namespace pty
