#pragma once

#include "coroutines.hpp"

#ifdef _WIN32
#include <io.h>
#include <windows.h>


#include <boost/capy/buffers.hpp>
#include <boost/capy/error.hpp>
#include <boost/capy/ex/async_waker.hpp>
#include <boost/capy/results.hpp>
#include <boost/capy/task.hpp>

#include <algorithm>
#include <array>
#include <atomic>
#include <cerrno>
#include <climits>
#include <condition_variable>
#include <cstddef>
#include <cstring>
#include <deque>
#include <fcntl.h>
#include <memory>
#include <mutex>
#include <system_error>
#include <thread>
#include <vector>
#else
#include <boost/corosio/posix_stream_descriptor.hpp>
#include <unistd.h>
#endif

namespace ssho {

inline bool configure_binary_stdio([[maybe_unused]] bool input = true) noexcept {
#ifdef _WIN32
    return (!input || _setmode(0, _O_BINARY) != -1) && _setmode(1, _O_BINARY) != -1;
#else
    return true;
#endif
}

#ifdef _WIN32
// SSH exec connects the worker's stdin and stdout to anonymous pipes. Dedicated
// blocking I/O threads keep those pipes from occupying Corosio scheduler
// threads, which remain available for TCP connect and Yamux coroutine work.
class stdio_stream final {
public:
    explicit stdio_stream(csio::io_context &, bool input_only = false)
        : input_fd_(GetStdHandle(STD_INPUT_HANDLE)), output_fd_(GetStdHandle(STD_OUTPUT_HANDLE)) {
        reader_ = std::thread([this] { read_loop(); });
        if (!input_only) writer_ = std::thread([this] { write_loop(); });
    }

    ~stdio_stream() {
        signal_stop();
        join_threads();
    }

    stdio_stream(const stdio_stream &) = delete;
    stdio_stream &operator=(const stdio_stream &) = delete;

    task<results<std::size_t>> read_some(capy::mutable_buffer buffer) {
        if (buffer.size() == 0)
            co_return {error_code{}, 0};
        for (;;) {
            {
                std::lock_guard lock(mutex_);
                if (!input_.empty()) {
                    auto &front = input_.front();
                    const std::size_t count = std::min(buffer.size(), front.size() - input_offset_);
                    std::memcpy(buffer.data(), front.data() + input_offset_, count);
                    input_offset_ += count;
                    input_size_ -= count;
                    if (input_offset_ == front.size()) {
                        input_.pop_front();
                        input_offset_ = 0;
                    }
                    input_space_.notify_one();
                    co_return {error_code{}, count};
                }
                if (input_eof_)
                    co_return {capy::error::eof, 0};
                if (stopping_)
                    co_return {capy::error::canceled, 0};
            }
            auto [error] = co_await readable_.wait();
            if (error)
                co_return {error, 0};
        }
    }

    template <capy::MutableBufferSequence BufferSequence>
    task<results<std::size_t>> read_some(const BufferSequence &buffers) {
        auto it = capy::buffer_sequence_begin(buffers);
        const auto end = capy::buffer_sequence_end(buffers);
        while (it != end && capy::mutable_buffer(*it).size() == 0)
            ++it;
        if (it == end)
            co_return {error_code{}, 0};
        co_return co_await read_some(capy::mutable_buffer(*it));
    }

    task<results<std::size_t>> write_some(capy::const_buffer buffer) {
        if (buffer.size() == 0)
            co_return {error_code{}, 0};
        auto request = std::make_shared<write_request>();
        {
            std::lock_guard lock(mutex_);
            request->data.swap(write_buffer_);
        }
        const auto *first = static_cast<const octet *>(buffer.data());
        request->data.assign(first, first + buffer.size());
        {
            std::lock_guard lock(mutex_);
            if (stopping_)
                co_return {capy::error::canceled, 0};
            writes_.push_back(request);
        }
        write_ready_.notify_one();
        auto [error] = co_await request->complete.wait();
        if (error)
            co_return {error, 0};
        co_return {request->error, request->written};
    }

    template <capy::ConstBufferSequence BufferSequence>
    task<results<std::size_t>> write_some(const BufferSequence &buffers) {
        auto it = capy::buffer_sequence_begin(buffers);
        const auto end = capy::buffer_sequence_end(buffers);
        while (it != end && capy::const_buffer(*it).size() == 0)
            ++it;
        if (it == end)
            co_return {error_code{}, 0};
        co_return co_await write_some(capy::const_buffer(*it));
    }

    void cancel() noexcept {
        signal_stop();
    }

private:
    struct write_request {
        std::vector<octet> data;
        std::size_t written = 0;
        std::error_code error;
        capy::async_waker complete;
    };

    void read_loop() noexcept {
        std::array<octet, 16 * 1024> buffer{};
        while (!stopping_) {
            DWORD count{};
            if (!ReadFile(input_fd_, buffer.data(), static_cast<DWORD>(buffer.size()), &count, nullptr))
                count = 0;
            std::unique_lock lock(mutex_);
            if (count <= 0) {
                input_eof_ = true;
                readable_.wake();
                return;
            }
            input_space_.wait(lock,
                              [this] { return stopping_ || input_size_ < max_buffered_input; });
            if (stopping_)
                return;
            const auto size = static_cast<std::size_t>(count);
            input_.emplace_back(buffer.begin(), buffer.begin() + count);
            input_size_ += size;
            readable_.wake();
        }
    }

    void write_loop() noexcept {
        for (;;) {
            std::shared_ptr<write_request> request;
            {
                std::unique_lock lock(mutex_);
                write_ready_.wait(lock, [this] { return stopping_ || !writes_.empty(); });
                if (writes_.empty())
                    return;
                request = std::move(writes_.front());
                writes_.pop_front();
            }
            while (request->written < request->data.size()) {
                const auto remaining = request->data.size() - request->written;
                DWORD count{};
                if (!WriteFile(output_fd_, request->data.data() + request->written,
                               static_cast<DWORD>(std::min<std::size_t>(remaining, MAXDWORD)), &count, nullptr)) {
                    request->error = {static_cast<int>(GetLastError()), std::system_category()};
                    break;
                }
                if (!count) {
                    request->error = std::make_error_code(std::errc::broken_pipe);
                    break;
                }
                request->written += static_cast<std::size_t>(count);
            }
            {
                std::lock_guard lock(mutex_);
                request->data.swap(write_buffer_);
            }
            request->complete.wake();
            if (request->error) {
                signal_stop();
                return;
            }
        }
    }

    void signal_stop() noexcept {
        if (stopping_.exchange(true))
            return;
        std::deque<std::shared_ptr<write_request>> pending;
        {
            std::lock_guard lock(mutex_);
            pending.swap(writes_);
            input_eof_ = true;
        }
        for (auto &request : pending) {
            request->error = capy::error::canceled;
            request->complete.wake();
        }
        input_space_.notify_all();
        write_ready_.notify_all();
        readable_.wake();
        if (reader_.joinable())
            CancelSynchronousIo(reader_.native_handle());
        if (writer_.joinable())
            CancelSynchronousIo(writer_.native_handle());
    }

    void join_threads() noexcept {
        if (reader_.joinable() && reader_.get_id() != std::this_thread::get_id())
            reader_.join();
        if (writer_.joinable() && writer_.get_id() != std::this_thread::get_id())
            writer_.join();
    }

    static constexpr std::size_t max_buffered_input = 1024 * 1024;
    const HANDLE input_fd_, output_fd_;
    std::mutex mutex_;
    std::condition_variable input_space_;
    std::condition_variable write_ready_;
    std::deque<std::vector<octet>> input_;
    std::size_t input_offset_ = 0;
    std::size_t input_size_ = 0;
    std::deque<std::shared_ptr<write_request>> writes_;
    // Recycle one buffer after WriteFile completes, even if the caller canceled.
    std::vector<octet> write_buffer_;
    capy::async_waker readable_;
    std::atomic<bool> stopping_ = false;
    bool input_eof_ = false;
    std::thread reader_;
    std::thread writer_;
};

#else
class stdio_stream final {
    csio::posix_stream_descriptor input_, output_;

public:
    explicit stdio_stream(csio::io_context &context, bool input_only = false)
        : input_(context), output_(context) {
        if (auto ec = input_.assign(STDIN_FILENO))
            throw std::system_error(ec);
        if (input_only) return;
        if (auto ec = output_.assign(STDOUT_FILENO))
            throw std::system_error(ec);
    }

    auto read_some(const auto &buffers) { return input_.read_some(buffers); }
    auto write_some(const auto &buffers) { return output_.write_some(buffers); }

    void cancel() noexcept {
        input_.cancel();
        output_.cancel();
    }
};
#endif

} // namespace ssho
