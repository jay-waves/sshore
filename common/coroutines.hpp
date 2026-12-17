#pragma once

#include "types.hpp"

#include <boost/capy/results.hpp>
#include <boost/capy/task.hpp>
#include <boost/corosio/io_context.hpp>

namespace ssho {

namespace csio = ::boost::corosio;
namespace capy = ::boost::capy;

template <typename T> using task = capy::task<T>;

template <typename... T> using results = capy::results<T...>;

} // namespace ssho
