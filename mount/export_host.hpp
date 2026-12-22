#pragma once

#include "export_fs.hpp"

namespace ssho::export_host {
str host_name();
export_fs::path login_home();
void configure_stdio();
int run(int argc, const char *const *argv);
}
