#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "mount_io.hpp"
#include "mount_protocol.hpp"
#include "mount_sftp.hpp"
#include "ssh_client.hpp"
#include "stdio_stream.hpp"
#include <libssh/sftp.h>
#include <cstdlib>
#include <fcntl.h>
#include <iostream>
#include <stdexcept>

namespace ssho {
int probe_rpc(bool readonly);
void check_listing(vec<str> names);

namespace {
using file = box<sftp_file_struct, decltype(&sftp_close)>;

vec<str> list(sftp_session session, const char *path) {
    box<sftp_dir_struct, decltype(&sftp_closedir)> dir(sftp_opendir(session, path), sftp_closedir);
    if (!dir)
        throw std::runtime_error("cannot open directory");
    vec<str> names;
    while (auto item = sftp_readdir(session, dir.get())) {
        box<sftp_attributes_struct, decltype(&sftp_attributes_free)> attrs(item, sftp_attributes_free);
        names.emplace_back(attrs->name);
    }
    if (!sftp_dir_eof(dir.get()))
        throw std::runtime_error("missing directory EOF");
    return names;
}

void check_read_only(sftp_session session) {
    sftp_attributes_struct size{};
    size.flags = SSH_FILEXFER_ATTR_SIZE;
    if (sftp_mkdir(session, "sub", 0700) == SSH_OK ||
        sftp_setstat(session, "file", &size) == SSH_OK ||
        sftp_rename(session, "file", "renamed") == SSH_OK ||
        sftp_unlink(session, "file") == SSH_OK || sftp_get_error(session) != SSH_FX_PERMISSION_DENIED)
        throw std::runtime_error("read-only export allowed a path mutation");
    file writer(sftp_open(session, "file", O_WRONLY | O_TRUNC, 0), sftp_close);
    file reader(sftp_open(session, "file", O_RDONLY, 0), sftp_close);
    if (writer || !reader || ssho_set_attributes(session, nullptr, reader->handle, &size,
                                                nullptr, 0, nullptr) == SSH_OK)
        throw std::runtime_error("invalid read-only handle permissions");
}

void check_read(sftp_session session, const char *path, str_view expected) {
    file handle(sftp_open(session, path, O_RDONLY, 0), sftp_close);
    char data[16]{};
    if (!handle || sftp_read(handle.get(), data, sizeof(data)) != int(expected.size()) ||
        str_view(data, expected.size()) != expected)
        throw std::runtime_error("invalid v3 file contents");
}

// Use the codec directly so neither mount extensions nor local permission checks apply.
void probe_v3(str_view scenario) {
    initialize_network();
    if (!configure_binary_stdio())
        throw std::runtime_error("cannot configure stdio");
    auto stream = start_mount_stream(0);
    box<ssh_session_struct, decltype(&ssh_free)> codec(ssh_new(), ssh_free);
    if (!codec)
        throw std::bad_alloc{};
    box<sftp_session_struct, decltype(&sftp_free)> session(sftp_new_channel(codec.get(), nullptr), sftp_free);
    if (!session)
        throw std::bad_alloc{};
    session->stream_read = read_mount_stream;
    session->stream_write = write_mount_stream;
    auto s = session.get();
    if (sftp_init(s) != SSH_OK)
        throw std::runtime_error("v3 negotiation failed");
    for (unsigned i = 0; i < sftp_extensions_get_count(s); ++i) {
        str_view name = sftp_extensions_get_name(s, i);
        if (name == directory_watch || name == end_markers || name == "snappy@jay-waves.github.io")
            throw std::runtime_error("unsolicited extension");
    }
    if (scenario == "v3-list")
        check_listing(list(s, "/listing"));
    else if (scenario == "v3-read-only")
        check_read_only(s);
    else if (scenario == "v3-read")
        check_read(s, "/item", "data");
    else if (scenario == "v3-boundaries") {
        if (list(s, "/") != vec<str>{"segment"})
            throw std::runtime_error("incorrect filtered listing");
        str path;
        for (int i = 0; i < 36; ++i)
            path += "segment/";
        check_read(s, (path + "visible").c_str(), "ok");
        vec<str> names{".ssho", "N", ".SSHO", "n", ".ssho.", "redirect"};
        if (auto alias = std::getenv("SSHO_TEST_SHORT_NAME"))
            names.emplace_back(alias);
        for (const auto &name : names) {
            if (auto item = sftp_stat(s, (name + "/private").c_str())) {
                sftp_attributes_free(item);
                throw std::runtime_error("visible management alias: " + name);
            }
        }
    } else
        throw std::runtime_error("unknown v3 scenario");
}
} // namespace
} // namespace ssho

int main(int argc, char **argv) try {
    const auto scenario = std::getenv("SSHO_MOUNT_SCENARIO");
    if (argc == 1 && scenario && std::string_view(scenario).starts_with("rpc-"))
        return ssho::probe_rpc(std::string_view(scenario) == "rpc-read-only");
    if (argc == 1 && scenario && std::string_view(scenario).starts_with("v3-")) {
        ssho::probe_v3(scenario);
        return 0;
    }
    return ssho::mount_main(argc, argv);
} catch (const std::exception &e) {
    std::cerr << e.what() << '\n';
    return 1;
}
