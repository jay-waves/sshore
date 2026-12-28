#pragma once

#include "probes.hpp"
#include "coroutines.hpp"

#include "yamux.hpp"

#include <boost/capy/buffers.hpp>
#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>
#include <boost/capy/results.hpp>
#include <boost/capy/task.hpp>

#include <algorithm>
#include <array>
#include <cstddef>
#include <system_error>
#include <vector>

namespace ssho::yamux {

template <typename Stream> task<results<frame>> read_frame(Stream &stream) {
    SSHO_PROBE(begin, yamux, 0, 0, 0);
    arr<std::byte, header_size> bytes{};
    auto [header_error, header_size] =
        co_await capy::read(stream, capy::mutable_buffer(bytes.data(), bytes.size()));
    if (header_error)
        co_return {header_error, {}};
    if (header_size != bytes.size())
        co_return {std::make_error_code(std::errc::io_error), {}};

    frame frame;
    if (!decode_header(bytes, &frame.header))
        co_return {std::make_error_code(std::errc::protocol_error), {}};
    if (frame.header.type == frame_type::data) {
        frame.payload.resize(frame.header.length);
        if (!frame.payload.empty()) {
            auto [payload_error, payload_size] = co_await capy::read(
                stream, capy::mutable_buffer(frame.payload.data(), frame.payload.size()));
            if (payload_error)
                co_return {payload_error, {}};
            if (payload_size != frame.payload.size())
                co_return {std::make_error_code(std::errc::io_error), {}};
        }
    }
    SSHO_PROBE(end, yamux, 0, 0, bytes.size() + frame.payload.size());
    co_return {error_code{}, std::move(frame)};
}

template <typename Stream>
task<results<std::size_t>> write_frame(Stream &stream, const frame &frame) {
    if (frame.payload.size() != (frame.header.type == frame_type::data ? frame.header.length : 0) ||
        frame.payload.size() > max_frame_size) {
        co_return {std::make_error_code(std::errc::invalid_argument), 0};
    }
    const auto header = encode_header(frame.header);
    const arr<capy::const_buffer, 2> buffers = {
        capy::const_buffer(header.data(), header.size()),
        capy::const_buffer(frame.payload.data(), frame.payload.size())};
    const std::size_t frame_size = header.size() + frame.payload.size();
    SSHO_PROBE(begin, yamux, 1, 0, frame_size);
    auto [error, size] = co_await capy::write(stream, buffers);
    if (error)
        co_return {error, size};
    if (size != frame_size)
        co_return {std::make_error_code(std::errc::io_error), size};
    SSHO_PROBE(end, yamux, 1, 0, size);
    co_return {error_code{}, size};
}

} // namespace ssho::yamux
