#include "../../pty/wire.hpp"
#include "ssh_client.hpp"
#include <doctest/doctest.h>
#ifndef _WIN32
#include <unistd.h>
#endif

namespace {
struct pipe_pair {
    pty::pipe_end input, output;

    pipe_pair() {
#ifdef _WIN32
        REQUIRE(CreatePipe(&input, &output, nullptr, 0));
#else
        int ends[2];
        REQUIRE(::pipe(ends) == 0);
        input = ends[0];
        output = ends[1];
#endif
    }
    pipe_pair(const pipe_pair &) = delete;
    ~pipe_pair() {
#ifdef _WIN32
        CloseHandle(input);
        if (output) CloseHandle(output);
#else
        ::close(input);
        if (output >= 0) ::close(output);
#endif
    }
    void finish() {
#ifdef _WIN32
        REQUIRE(CloseHandle(output));
        output = nullptr;
#else
        REQUIRE(::close(output) == 0);
        output = -1;
#endif
    }
};

TEST_CASE("pty-wire: endpoint exit interrupts idle stdin and flushes stdout") {
    ssho::initialize_network();
    pipe_pair in, out;
    for (int i = 0; i < 16; ++i) {
        int result = pty::over_pipes(in.input, out.output, [](pty::socket_pair &sockets) -> int {
            return ::send(sockets.local.native_handle(), "x", 1, 0);
        });
        REQUIRE(result == 1);
        char byte{};
#ifdef _WIN32
        DWORD n{};
        REQUIRE(ReadFile(out.input, &byte, 1, &n, nullptr));
        REQUIRE(n == 1);
#else
        REQUIRE(::read(out.input, &byte, 1) == 1);
#endif
        CHECK(byte == 'x');
    }
}

TEST_CASE("pty-wire: stdin EOF leaves the output direction open") {
    ssho::initialize_network();
    pipe_pair in, out;
    in.finish();
    CHECK(pty::over_pipes(in.input, out.output, [](pty::socket_pair &sockets) -> int {
        char byte{};
        auto fd = sockets.local.native_handle();
        if (::recv(fd, &byte, 1, 0) != 0) return -1;
        return ::send(fd, "x", 1, 0);
    }) == 1);
}
}
