#pragma once

#include "../coroutines.hpp"
#include "../vsock.hpp"
#include <boost/capy/buffers.hpp>
#include <boost/capy/error.hpp>
#include <boost/capy/ex/async_waker.hpp>
#include <algorithm>
#include <atomic>
#include <latch>
#include <thread>

namespace ssho {

// Hyper-V sockets cannot be assigned to Corosio's AF_INET or AF_UNIX
// services. One completion port serves both directions of the Yamux link.
class vsock_stream final {
    struct operation : OVERLAPPED {
        std::shared_ptr<capy::async_waker> ready = std::make_shared<capy::async_waker>();
        std::latch completed{1};
        DWORD error{}, bytes{};
        operation() : OVERLAPPED{} {}
    };

    wil::unique_socket socket_;
    wil::unique_handle port_;
    std::atomic<bool> stopped_{};
    std::jthread pump_;

    void dispatch() noexcept {
        for (;;) {
            DWORD bytes{};
            ULONG_PTR key{};
            OVERLAPPED *raw{};
            BOOL ok = GetQueuedCompletionStatus(port_.get(), &bytes, &key, &raw, INFINITE);
            if (!raw) return;
            auto &op = *static_cast<operation *>(raw);
            op.error = ok ? ERROR_SUCCESS : GetLastError();
            op.bytes = bytes;
            auto ready = op.ready;
            op.completed.count_down();
            ready->wake();
        }
    }

    task<results<usize>> transfer(WSABUF buffer, bool write) {
        if (stopped_) co_return {capy::error::canceled, 0};
        if (!buffer.len) co_return {error_code{}, 0};
        operation op;
        DWORD flags{};
        int rc = write ? WSASend(socket_.get(), &buffer, 1, nullptr, 0, &op, nullptr)
                       : WSARecv(socket_.get(), &buffer, 1, nullptr, &flags, &op, nullptr);
        if (rc == SOCKET_ERROR) {
            int code = WSAGetLastError();
            if (code != WSA_IO_PENDING) co_return {error_code(code, std::system_category()), 0};
        }
        // Cancellation must retire the OVERLAPPED before the coroutine
        // releases its buffer. Hyper-V can report ERROR_CONNECTION_ABORTED.
        if (stopped_) CancelIoEx(reinterpret_cast<HANDLE>(socket_.get()), &op);
        auto [error] = co_await op.ready->wait();
        if (error) {
            CancelIoEx(reinterpret_cast<HANDLE>(socket_.get()), &op);
            op.completed.wait();
            co_return {error, 0};
        }
        if (op.error) {
            if (stopped_) co_return {capy::error::canceled, 0};
            co_return {error_code(static_cast<int>(op.error), std::system_category()), 0};
        }
        if (!write && !op.bytes) co_return {capy::error::eof, 0};
        co_return {error_code{}, static_cast<usize>(op.bytes)};
    }

    template<class Buffer, class Buffers>
    static WSABUF first(const Buffers &buffers) {
        auto it = capy::buffer_sequence_begin(buffers);
        const auto end = capy::buffer_sequence_end(buffers);
        for (; it != end; ++it) {
            Buffer b(*it);
            if (b.size()) return {static_cast<ULONG>((std::min<usize>)(b.size(), MAXDWORD)),
                                  const_cast<char *>(static_cast<const char *>(b.data()))};
        }
        return {};
    }

public:
    explicit vsock_stream(wil::unique_socket socket) : socket_(std::move(socket)),
        port_(CreateIoCompletionPort(reinterpret_cast<HANDLE>(socket_.get()), nullptr, 1, 1)) {
        if (!port_) throw std::system_error(GetLastError(), std::system_category(), "VSOCK IOCP");
        pump_ = std::jthread([this] { dispatch(); });
    }
    ~vsock_stream() {
        cancel();
        PostQueuedCompletionStatus(port_.get(), 0, 0, nullptr);
    }
    void cancel() noexcept {
        stopped_ = true;
        CancelIoEx(reinterpret_cast<HANDLE>(socket_.get()), nullptr);
    }
    template<class Buffers> auto read_some(const Buffers &buffers) {
        return transfer(first<capy::mutable_buffer>(buffers), false);
    }
    template<class Buffers> auto write_some(const Buffers &buffers) {
        return transfer(first<capy::const_buffer>(buffers), true);
    }
};
} // namespace ssho
