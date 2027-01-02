#include "mount_session.hpp"

namespace ssho {
using namespace mount_detail;

mount_client::state::state(mount_loop &loop) : mounts{false}, rpc(loop) {}
mount_client::state::state(mount_loop &loop, ssh_channel_stream &stream) : mounts{true}, rpc(loop, stream) {}

mount_client::mount_client(mount_loop &loop, ssh_channel_stream &channel,
                           const str &path, bool rw, str_view scope)
    : impl(std::make_unique<state>(loop, channel)) {
    if (!valid_mount_root(path)) throw std::invalid_argument("Invalid mount root");
    impl->mounts.writable = rw;
    initialize(path, scope);
}

mount_client::mount_client(mount_loop &loop)
    : impl(std::make_unique<state>(loop)) {
    initialize({}, {});
}

const str &mount_client::remote_root() const { return impl->mounts.root; }
const str &mount_client::remote_hostname() const { return impl->mounts.hostname; }
const str &mount_client::remote_home() const { return impl->mounts.home; }
bool mount_client::uses_windows_paths() const { return impl->mounts.windows_paths; }
bool mount_client::read_write() const { return impl->mounts.writable; }

void mount_client::initialize(str_view name, str_view key) {
    const auto root = impl->next_fid++;
    arr batch{sfs::negotiate(true, true, true),
              request(msg::attach{root, u8(impl->mounts.writable), name})};
    if (impl->exchange(batch, [&](u32 i, response &r) {
            if (r.kind == sfs::result::status) throw std::runtime_error("Export attachment failed");
            if (i == 0) {
                auto negotiated = r.decode<sfs::negotiated>();
                if (negotiated.revision != sfs::protocol || negotiated.msize < 2 * transfer_block ||
                    negotiated.msize > sfs::max_frame)
                    throw std::runtime_error("Unsupported shoreFS version or frame size");
            } else impl->mounts.attached(key, root, r);
        }))
        throw std::runtime_error("Cannot initialize mount RPC");
    if (impl->mounts.notifications) impl->rpc.listen();
    auto top = resolve("/");
    if (!top || top->name != "/" || !top->info.directory)
        throw std::runtime_error("Cannot resolve exported root");
    impl->mounts.virtual_root = top->info.id.path;
    impl->cache.publish(impl->mounts.reference(impl->mounts.locate("/")), top->info);
}

bool mount_client::mounted(const str &point) {
    auto guard = impl->queue.acquire();
    return !impl->call(msg::mounted{point}, {}, &guard);
}

bool mount_client::connected() {
    if (impl->rpc.over_ssh()) (void)resolve("/");
    auto guard = impl->queue.acquire();
    return impl->rpc.connected();
}

mount_client::~mount_client() = default;
} // namespace ssho
