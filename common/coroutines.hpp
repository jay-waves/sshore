#pragma once

#include "types.hpp"

#include <boost/capy/results.hpp>
#include <boost/capy/task.hpp>
#include <boost/corosio/io_context.hpp>
#include <boost/capy/ex/run_async.hpp>
#include <exception>
#include <type_traits>
#include <variant>

namespace ssho {

namespace csio = ::boost::corosio;
namespace capy = ::boost::capy;

template <typename T> using task = capy::task<T>;

template <typename... T> using results = capy::results<T...>;

inline bool operation_failed(const std::exception_ptr &error) noexcept { return bool(error); }

template<class... T>
bool operation_failed(const results<T...> &result) noexcept {
    return bool(std::get<0>(result));
}

template <typename Operation>
int run(csio::io_context &context, Operation operation) {
    int status = 0;
    capy::run_async(context.get_executor(), [&](auto result) noexcept {
        status = operation_failed(result) ? 1 : 0;
    })(std::move(operation));
    context.run();
    context.restart();
    return status;
}

} // namespace ssho
