#ifdef PROBE_WOLFSSH
#include <wolfssh/ssh.h>
#include <cstdio>
#else
#include <libssh/libssh.h>
#endif

// Keep equivalent client entry points reachable without contacting a server.
template<class T>
void retain(T fn) {
    static T volatile entry;
    entry = fn;
}

int main() {
#ifdef PROBE_WOLFSSH
    retain(wolfSSH_new);
    retain(wolfSSH_SetUsername);
    retain(wolfSSH_SetUserAuth);
    retain(wolfSSH_CTX_SetPublicKeyCheck);
    retain(wolfSSH_set_fd);
    retain(wolfSSH_SetChannelType);
    retain(wolfSSH_connect);
    retain(wolfSSH_stream_read);
    retain(wolfSSH_stream_send);
    retain(wolfSSH_shutdown);
    retain(wolfSSH_free);
    if (wolfSSH_Init() != WS_SUCCESS) return 1;
    auto ctx = wolfSSH_CTX_new(WOLFSSH_ENDPOINT_CLIENT, nullptr);
    if (!ctx) return 1;
    std::puts(wolfSSH_CTX_GetAlgoListKex(ctx));
    std::puts(wolfSSH_CTX_GetAlgoListKey(ctx));
    std::puts(wolfSSH_CTX_GetAlgoListCipher(ctx));
    std::puts(wolfSSH_CTX_GetAlgoListMac(ctx));
    wolfSSH_CTX_free(ctx);
    return wolfSSH_Cleanup();
#else
    retain(ssh_new);
    retain(ssh_options_set);
    retain(ssh_get_server_publickey);
    retain(ssh_get_publickey_hash);
    retain(ssh_userauth_password);
    retain(ssh_userauth_publickey);
    retain(ssh_connect);
    retain(ssh_channel_new);
    retain(ssh_channel_open_session);
    retain(ssh_channel_request_exec);
    retain(ssh_channel_read_nonblocking);
    retain(ssh_channel_write);
    retain(ssh_channel_close);
    retain(ssh_channel_free);
    retain(ssh_disconnect);
    retain(ssh_free);
    if (ssh_init() != SSH_OK) return 1;
    return ssh_finalize();
#endif
}
