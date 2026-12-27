#include "coroutines.hpp"
#include "ssh_client.hpp"
#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>
#include <boost/capy/when_all.hpp>
#include <boost/corosio/tcp_acceptor.hpp>
#include <boost/corosio/tcp_socket.hpp>
#include <chrono>
#include <iostream>

namespace {
using namespace ssho;
constexpr usize size = 4 << 20;
constexpr usize block = 32 << 10;

template<bool sending>
task<results<>> transfer(csio::tcp_socket &socket, char *buffer) {
    for (usize n = 0; n < size; n += block) {
        if constexpr (sending) {
            auto [ec, sent] = co_await capy::write(socket, capy::const_buffer(buffer, block));
            if (ec || sent != block) co_return {ec ? ec : std::make_error_code(std::errc::io_error)};
        } else {
            auto [ec, received] = co_await capy::read(socket, capy::mutable_buffer(buffer, block));
            if (ec || received != block) co_return {ec ? ec : std::make_error_code(std::errc::io_error)};
        }
    }
    co_return {error_code{}};
}

task<results<>> loopback(csio::io_context &context) {
    csio::tcp_acceptor listener(context);
    if (auto ec = listener.open()) co_return {ec};
    if (auto ec = listener.bind({csio::ipv4_address::loopback(), 0})) co_return {ec};
    if (auto ec = listener.listen()) co_return {ec};
    csio::tcp_socket sender(context);
    auto [connected] = co_await sender.connect(listener.local_endpoint());
    if (connected) co_return {connected};
    auto [accepted, receiver] = co_await listener.accept();
    if (accepted) co_return {accepted};

    str payload(block, 0), scratch(block, 0);
    using clock = std::chrono::steady_clock;
    const auto start = clock::now();
    usize rounds = 0;
    do {
        auto [ec, rx, tx] = co_await capy::when_all(
            transfer<false>(receiver, scratch.data()), transfer<true>(sender, payload.data()));
        if (ec) co_return {ec};
        ++rounds;
    } while (clock::now() - start < std::chrono::seconds(1));
    const double seconds = std::chrono::duration<double>(clock::now() - start).count();
    std::cout << "RawLoopbackBulk  n=" << rounds << "  ns/op=" << seconds * 1e9 / rounds
              << "  MB/s=" << rounds * size / seconds / 1e6 << '\n';
    co_return {error_code{}};
}
} // namespace

int main() {
    ssho::initialize_network();
    ssho::csio::io_context context{1};
    return ssho::run(context, loopback(context));
}
