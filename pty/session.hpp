#pragma once
#include <memory>
#include <optional>
#include <string_view>

struct session {
    virtual ~session() = default;
    virtual void send(std::string_view bytes) = 0;
    virtual void resize(short columns, short rows) = 0;
    virtual std::optional<int> poll() = 0;
};

std::unique_ptr<session> start_local(std::string_view command);
void emit(std::string_view bytes);
