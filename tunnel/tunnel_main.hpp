#pragma once

#include <initializer_list>
#include <string_view>
#include "ssh_client.hpp"
#include "tunnel_setup.hpp"
#include <stdexcept>

namespace ssho {
struct tunnel_options {
    const cxxopts::ParseResult &args;
    u8 profile;
    bool peer;
    str required(const str &) const;
    u32 target() const;
    str resource() const {
        auto key = required("resource");
        if (!valid_resource(key))
            throw std::invalid_argument("Invalid tunnel resource");
        return key;
    }
    void only(std::initializer_list<std::string_view>) const;

    int connect(const str &command, const ssh_handler &handler) const;
};

cxxopts::Options tunnel_options_for_role();
int serve_tunnel(const tunnel_options &);
} // namespace ssho
