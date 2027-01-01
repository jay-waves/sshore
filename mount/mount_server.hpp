#pragma once

#include "coroutines.hpp"

namespace ssho {
class ssh_channel_stream;
namespace export_server {
struct sfs_session;
int serve_export(csio::io_context &, sfs_session &, ssh_channel_stream *reverse = nullptr,
                 bool managed = false);
} // namespace export_server
} // namespace ssho
