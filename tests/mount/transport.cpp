#include "byte_order.hpp"
#include "mount_protocol.hpp"
#include <doctest/doctest.h>
#include <libssh/sftp.h>
#include <algorithm>
#include <cstring>

namespace {
using namespace ssho;

// Drive the same libssh codec as a reverse mount, including fragmented input.
struct stream {
    box<ssh_session_struct, decltype(&ssh_free)> session{ssh_new(), ssh_free};
    box<sftp_session_struct, decltype(&sftp_free)> client{sftp_new_channel(session.get(), nullptr), sftp_free};
    static inline thread_local str_view input;
    static inline thread_local u32 last_id;

    stream() {
        REQUIRE(client);
        client->stream_read = [](void *out, u32 size) {
            auto n = std::min<usize>({input.size(), size, 3});
            std::memcpy(out, input.data(), n);
            input.remove_prefix(n);
            return int(n);
        };
        client->stream_write = [](const void *data, u32 size, const void *, u32) {
            if (size < 9)
                return SSH_ERROR;
            last_id = load_uint<u32>(static_cast<const char *>(data) + 5);
            return SSH_OK;
        };
        client->ssho_watch_ack = [](void *, void *token, u32 status) {
            *static_cast<u32 *>(token) = status;
        };
    }

    int deliver(u8 type, u32 id, u32 value, str_view body = {}) {
        str packet(13, 0);
        store_uint(packet.data(), u32(9 + body.size()));
        packet[4] = char(type);
        store_uint(packet.data() + 5, id);
        store_uint(packet.data() + 9, value);
        packet += body;
        input = packet;
        return sftp_read_and_dispatch(client.get());
    }
};
} // namespace

TEST_CASE_FIXTURE(stream, "mount-watch: notifications and reversed acknowledgements across ID wrap") {
    u32 first = 99, second = 99;
    str event;
    client->ssho_owner = &event;
    client->ssho_change = [](void *out, const char *data, u32 len) {
        static_cast<str *>(out)->assign(data, len);
        return 0;
    };
    client->id_counter = UINT32_MAX - 1;
    REQUIRE(ssho_watch_begin(client.get(), "/a", "", &first) == SSH_OK);
    CHECK(last_id == UINT32_MAX);
    REQUIRE(ssho_watch_begin(client.get(), "/b", "", &second) == SSH_OK);
    CHECK(last_id == 1);
    REQUIRE(deliver(SSH_FXP_STATUS, 1, SSH_FX_NO_SUCH_FILE) == SSH_OK);
    CHECK(second == SSH_FX_NO_SUCH_FILE);
    CHECK(first == 99);
    REQUIRE(deliver(directory_change, 0, 2, "/a") == SSH_OK);
    CHECK(event == "/a");
    CHECK(client->active == 1);
    REQUIRE(deliver(SSH_FXP_STATUS, UINT32_MAX, SSH_FX_OK) == SSH_OK);
    CHECK(first == SSH_FX_OK);
    CHECK(client->active == 0);
    CHECK(deliver(SSH_FXP_STATUS, 1, SSH_FX_OK) == SSH_ERROR);
}

TEST_CASE_FIXTURE(stream, "mount-watch: reject unsolicited or malformed events") {
    SUBCASE("extension absent") {
        CHECK(deliver(directory_change, 0, 1, "/") == SSH_ERROR);
    }
    SUBCASE("nonzero ID or trailing bytes") {
        client->ssho_change = [](void *, const char *, u32) { return 0; };
        CHECK(deliver(directory_change, 1, 1, "/") == SSH_ERROR);
        CHECK(deliver(directory_change, 0, 1, "/x") == SSH_ERROR);
    }
    CHECK(sftp_get_error(client.get()) == SSH_FX_BAD_MESSAGE);
}

TEST_CASE_FIXTURE(stream, "mount-transport: failed frame releases its ID and prevents further writes") {
    u32 token{};
    client->stream_write = [](const void *, u32, const void *, u32) { return SSH_ERROR; };
    CHECK(ssho_watch_begin(client.get(), "/", "", &token) == SSH_ERROR);
    CHECK(client->requests[client->id_counter % SSHO_REQUEST_SLOTS].id == 0);
    CHECK(client->active == 0);
    client->stream_write = [](const void *, u32, const void *, u32) { return SSH_OK; };
    CHECK(ssho_watch_begin(client.get(), "/", "", &token) == SSH_ERROR);
    CHECK(sftp_get_error(client.get()) == SSH_FX_CONNECTION_LOST);
}

TEST_CASE_FIXTURE(stream, "mount-watch: a v3 peer can decline watches and still accept writes") {
    client->ssho_change = [](void *, const char *, u32) { return 0; };
    input = str_view("\0\0\0\5\2\0\0\0\3", 9);
    REQUIRE(sftp_init(client.get()) == SSH_OK);
    CHECK(client->ssho_change == nullptr);
    u32 token{};
    CHECK(ssho_watch_begin(client.get(), "/", "", &token) == SSH_ERROR);
    CHECK(sftp_get_error(client.get()) == SSH_FX_OP_UNSUPPORTED);

    box<ssh_string_struct, decltype(&ssh_string_free)> handle(ssh_string_from_char("file"), ssh_string_free);
    REQUIRE(handle);
    sftp_file_struct file{};
    file.sftp = client.get();
    file.handle = handle.get();
    static thread_local const void *borrowed;
    static thread_local u32 body_size;
    client->stream_write = [](const void *data, u32 size, const void *body, u32 length) {
        const auto *header = static_cast<const u8 *>(data);
        if (load_uint<u32>(header) != size + length - 4 || header[4] != SSH_FXP_WRITE)
            return SSH_ERROR;
        last_id = load_uint<u32>(header + 5);
        borrowed = body;
        body_size = length;
        return SSH_OK;
    };
    for (usize size : {32767, 32768}) {
        str data(size, 'x');
        box<sftp_aio_struct, decltype(&sftp_aio_free)> aio(nullptr, sftp_aio_free);
        REQUIRE(sftp_aio_begin_write(&file, data.data(), size, std::out_ptr(aio)) == isize(size));
        CHECK(body_size == (size < 32768 ? 0 : size));
        if (body_size)
            CHECK(borrowed == data.data());
        REQUIRE(deliver(SSH_FXP_STATUS, last_id, SSH_FX_OK, str(8, 0)) == SSH_OK);
        CHECK(sftp_aio_wait_write(std::inout_ptr(aio)) == isize(size));
    }
}
