#include "stdio_stream.hpp"
#include "io_mode.hpp"
#include <boost/capy/error.hpp>
#include <boost/capy/ex/run.hpp>
#include <boost/capy/ex/this_coro.hpp>
#include <boost/capy/ex/thread_pool.hpp>
#include <boost/corosio/win_stream_handle.hpp>
#include <wil/resource.h>
#include <algorithm>
#include <atomic>
#include <stop_token>

namespace ssho {

struct stdio_stream::endpoint {
    HANDLE handle;
    csio::win_stream_handle stream;
    std::optional<capy::thread_pool> blocking;
    std::stop_source stop;

    endpoint(csio::io_context &context, DWORD id)
        : handle(GetStdHandle(id)), stream(context) {
        if (!windows::overlapped(handle)) {
            blocking.emplace(1);
            return;
        }
        // The CRT still owns the standard handle.
        wil::unique_handle copy;
        if (!DuplicateHandle(GetCurrentProcess(), handle, GetCurrentProcess(), copy.put(),
                             0, FALSE, DUPLICATE_SAME_ACCESS))
            throw std::system_error(GetLastError(), std::system_category());
        if (auto ec = stream.assign(reinterpret_cast<uintptr_t>(copy.get())))
            throw std::system_error(ec, "assign stdio");
        copy.release();
    }

    void cancel() noexcept {
        stop.request_stop();
        stream.cancel();
    }

    // CreatePipe and ordinary redirects cannot be attached to an IOCP.
    // Keep the caller's buffer alive until the synchronous syscall returns.
    template<class Buffer>
    task<results<usize>> transfer(Buffer buffer) {
        constexpr bool reading = std::is_same_v<Buffer, capy::mutable_buffer>;
        const auto token = co_await capy::this_coro::stop_token;
        const auto id = GetCurrentThreadId();
        std::atomic_bool active{false};
        auto interrupt = [&] {
            if (!active || GetCurrentThreadId() == id) return;
            wil::unique_handle thread(OpenThread(THREAD_TERMINATE, FALSE, id));
            // Cancellation may arrive between the stop check and the syscall.
            while (active && thread && !CancelSynchronousIo(thread.get()))
                Sleep(1);
        };
        std::stop_callback local(stop.get_token(), interrupt);
        std::stop_callback caller(token, interrupt);
        active = true;
        if (token.stop_requested() || stop.stop_requested()) {
            active = false;
            co_return {capy::error::canceled, 0};
        }
        DWORD count{};
        const auto size = static_cast<DWORD>((std::min)(buffer.size(), usize(MAXDWORD)));
        BOOL ok;
        if constexpr (reading)
            ok = ReadFile(handle, buffer.data(), size, &count, nullptr);
        else
            ok = WriteFile(handle, buffer.data(), size, &count, nullptr);
        const auto error = ok ? ERROR_SUCCESS : GetLastError();
        active = false;
        if (error == ERROR_OPERATION_ABORTED) co_return {capy::error::canceled, 0};
        if (reading && (error == ERROR_BROKEN_PIPE || (ok && !count)))
            co_return {capy::error::eof, 0};
        co_return {error_code(error, std::system_category()), count};
    }
};

stdio_stream::stdio_stream(csio::io_context &context, bool input_only)
    : input_(std::make_unique<endpoint>(context, STD_INPUT_HANDLE)) {
    if (!input_only) output_ = std::make_unique<endpoint>(context, STD_OUTPUT_HANDLE);
}

stdio_stream::~stdio_stream() = default;

task<results<usize>> stdio_stream::read_some(capy::mutable_buffer buffer) {
    if (!buffer.size()) co_return {error_code{}, 0};
    if (input_->stop.stop_requested()) co_return {capy::error::canceled, 0};
    if (!input_->blocking) co_return co_await input_->stream.read_some(buffer);
    co_return co_await capy::run(input_->blocking->get_executor())(input_->transfer(buffer));
}

task<results<usize>> stdio_stream::write_some(capy::const_buffer buffer) {
    if (!buffer.size()) co_return {error_code{}, 0};
    if (!output_ || output_->stop.stop_requested()) co_return {capy::error::canceled, 0};
    if (!output_->blocking) co_return co_await output_->stream.write_some(buffer);
    co_return co_await capy::run(output_->blocking->get_executor())(output_->transfer(buffer));
}

void stdio_stream::cancel() noexcept {
    input_->cancel();
    if (output_) output_->cancel();
}

} // namespace ssho
