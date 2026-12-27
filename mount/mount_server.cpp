#include "byte_order.hpp"
#include "export_host.hpp"
#include "export_packet.hpp"
#include "export_reads.hpp"
#include "export_watch.hpp"
#include "fs_rpc.hpp"
#include "mount_link.hpp"
#include "mount_protocol.hpp"
#include "snappy_frame.hpp"
#include "ssh_client.hpp"
#include <algorithm>
#include <array>
#include <atomic>
#include <bit>
#include <filesystem>
#include <iostream>
#include <libssh/sftp.h>
#include <memory>
#include <stdexcept>

namespace {
using namespace ssho;
using namespace ssho::export_server;
using fio::file;
using export_fs::creation;
constexpr u32 max_handles = 1024;
constexpr u32 max_packet = rpc::max_frame;
static_assert(u8(rpc::op::read) == SSH_FXP_READ);
static_assert(rpc::snapshot_fields == (SSH_FILEXFER_ATTR_SIZE | SSH_FILEXFER_ATTR_PERMISSIONS |
                                      SSH_FILEXFER_ATTR_ACMODTIME));

fs::path relative_path(str_view name) {
    if (name.starts_with('/'))
        name.remove_prefix(1);
    if (name.empty())
        name = ".";
    if (name.find_first_of("\\:") != name.npos || name.contains('\0'))
        throw failure{rpc::code::denied};
    fs::path path(std::u8string_view(
        reinterpret_cast<const char8_t *>(name.data()), name.size()));
    if (path.has_root_path() || std::ranges::find(path, "..") != path.end())
        throw failure{rpc::code::denied};

    path = path.lexically_normal();
    if (path.filename().empty())
        path = path.parent_path();
    return path;
}

creation creation_mode(u32 flags) {
    constexpr u32 access = rpc::read | rpc::write;
    constexpr u32 create = rpc::create | rpc::exclusive | rpc::truncate;
    if (!(flags & rpc::write) && (flags & rpc::append))
        throw failure{rpc::code::denied};
    if (!(flags & access) || (flags & ~(access | create | rpc::append)))
        throw failure{rpc::code::unsupported};
    if ((flags & rpc::exclusive) && !(flags & rpc::create))
        throw failure{rpc::code::unsupported};
    if (!(flags & create))
        return creation::open_existing;
    if (!(flags & rpc::write))
        throw failure{rpc::code::denied};
    if (flags & rpc::exclusive)
        return creation::only_if_not_exist;
    return flags & rpc::create ? creation::if_needed : creation::open_existing;
}

struct directory {
    bool filter_root;
    fio::dir handle;
    directory_cursor cursor;

    directory(fio::dir h, bool filter)
        : filter_root(filter), handle(std::move(h)), cursor(handle, filter) {}

    // Keep the OS cursor, not a snapshot of the whole directory.
    opt<reply> ahead;
    bool exhausted{};

    reply read(u32 id, bool markers) {
        if (!markers)
            return page(id);
        if (exhausted && !ahead)
            return status(id, rpc::code::eof);
        auto current = ahead ? std::move(*ahead) : page(id);
        ahead.reset();
        if (current.type() != SSH_FXP_NAME)
            return current;
        current.set_id(id);
        if (!exhausted) {
            auto next = page(0);
            if (next.type() == SSH_FXP_NAME)
                ahead.emplace(std::move(next));
        }
        if (!ahead)
            current.data.push_back(1);
        return current;
    }

    reply page(u32 id, bool stream = false) {
        reply out(stream ? u8(rpc::result::page) : SSH_FXP_NAME, id);
        const auto limit = stream ? transfer_block : 32 * 1024u;
        out.number(0);
        u32 count{};
        while (out.data.size() < limit) {
            auto entry = cursor.next();
            if (!entry) {
                exhausted = true;
                if (stream) out.data[reply::prefix] = char(rpc::result::last);
                break;
            }
            out.string(entry->name);
            if (!stream) out.string({}); // SFTP v3 longname.
            out.attributes(entry->size, entry->mode, entry->atime, entry->mtime);
            ++count;
        }
        if (!stream && !count) return status(id, rpc::code::eof);
        out.set_count(count);
        return out;
    }
};

struct session {
    fio::dir root;
    bool read_only;
    fs::path cwd;
    bool stats;
    bool exclude_tree;
    export_link &link;
    bool markers{};
    bool native_rpc{};
    u64 page_bytes{};
    bool snappy{};
    str decoded_write;
    box<export_fs::directory_watches> watches;

    str select(str_view request) {
        if (request.empty() || (request.front() != 'r' && request.front() != 'w') ||
            !valid_mount_root(request.substr(1)))
            throw std::invalid_argument("Invalid mount root");
        read_only = request.front() == 'r';
        auto home = export_host::login_home();
        auto path = requested_root(request.substr(1), home);
        auto selected = select_root(path);
        auto login = wire_path(home);
        if (!valid_resolved_root(login) || !valid_resolved_root(selected.name))
            throw std::runtime_error("Invalid export directory");
        root = std::move(selected.handle);
        return str("\n") + selected.platform + "\n" + login + "\n" + selected.name;
    }

    enum class source { local, direct, reverse };

    void negotiate(input in, reply &version, source mode) {
        opt<str_view> request;
        bool requested = false;
        while (!in.data.empty()) {
            auto name = in.string();
            auto value = in.string();
            if (name == mount_identity) {
                if (request)
                    throw std::invalid_argument("Duplicate mount request");
                request = value;
                continue;
            }
            if (value != "1")
                continue;
            markers |= name == end_markers;
            snappy |= name == "snappy@jay-waves.github.io";
            requested |= name == directory_watch;
        }
        if (request || mode != source::local) {
            if (!request || (mode != source::direct && *request != "peer"))
                throw std::invalid_argument("Missing or invalid mount request");
            auto paths = mode == source::direct ? select(*request) : str{};
            version.string(mount_identity);
            version.string(str(read_only ? "r" : "w") + (stats ? "1" : "0") +
                           export_host::host_name() + paths);
            requested &= read_only;
        }
        if (snappy) {
            version.string("snappy@jay-waves.github.io");
            version.string("1");
        }
        if (markers) {
            version.string(end_markers);
            version.string("1");
        }
        if (requested && enable_watches()) {
            version.string(directory_watch);
            version.string("1");
        }
    }

    bool enable_watches() {
        try {
            watches = std::make_unique<export_fs::directory_watches>([this](str_view path) {
                reply event(directory_change, 0);
                event.string(path);
                event.send(link);
            });
        } catch (const std::system_error &) {
            return false; // Advisory only. Normal TTL caching still works.
        }
        return true;
    }

    fs::path resolve_path(str_view name, const directory *parent = nullptr) const {
        auto path = relative_path(name);
        if (!parent && !cwd.empty() && !name.starts_with('/'))
            path = path == "." ? cwd : cwd / path;
        if (parent ? parent->filter_root : exclude_tree) {
            const auto first = *path.begin();
            if (management_name(first))
                throw failure{rpc::code::denied};
            // Reject DOS aliases of hidden root entries.
            if (management_alias(first))
                throw failure{rpc::code::denied};
        }
        return path;
    }

    struct entry {
        file f;
        u32 access;
        alignas(std::atomic_ref<u64>::required_alignment) u64 extent_hint{};
    };
    // Only the stream owner inserts or removes handles, between read groups.
    hash_map<str, entry> files;
    hash_map<str, directory> directories;
    u64 next = 0;

    static auto &require_handle(auto &handles, const str &key) {
        auto it = handles.find(key);
        if (it == handles.end())
            throw failure{rpc::code::failure};
        return it->second;
    }

    entry &file_for(input &in, u32 permission) {
        auto &item = require_handle(files, str(in.string()));
        if (!(item.access & permission))
            throw failure{rpc::code::denied};
        return item;
    }

    void check_capacity() const {
        if (files.size() + directories.size() >= max_handles)
            throw failure{rpc::code::failure};
    }

    reply open(input in, u32 id, bool combined, const directory *parent = nullptr) {
        u32 flags = rpc::read;
        bool writable_on_create = true;
        if (native_rpc) {
            flags = in.number();
            if (flags == rpc::directory)
                return mutate(in, SSH_FXP_MKDIR, id);
            writable_on_create = (in.number() & 0200) != 0;
        }
        auto name = in.string();
        if (!combined) {
            flags = in.number();
            auto attrs = in.number();
            if (attrs == rpc::attr_mode)
                writable_on_create = (in.number() & 0200) != 0;
            else if (attrs)
                throw failure{rpc::code::unsupported};
        }
        in.finish();
        auto path = resolve_path(name, parent);
        const bool write = flags & rpc::write;
        if (write && read_only)
            throw failure{rpc::code::denied};
        const auto create = creation_mode(flags);
        check_capacity();
        const auto &base = parent ? parent->handle : root;
        auto access = write ? export_fs::access::write : export_fs::access::read;
        auto f = export_fs::open_file(base, path, access, create, writable_on_create);
        if (flags & rpc::truncate)
            f.resize(0);
        auto key = std::to_string(++next);
        reply out(combined ? SSH_FXP_EXTENDED_REPLY : SSH_FXP_HANDLE, id);
        out.string(key);
        const auto extent = combined ? out.attributes(f) : 0;
        files.emplace(key, entry{std::move(f), flags, extent});
        return out;
    }

    reply space(input in, u32 id) {
        auto path = resolve_path(in.string());
        in.finish();
        auto target = export_fs::open_file(root, path, export_fs::access::inspect);
        reply out(SSH_FXP_EXTENDED_REPLY, id);
        for (auto value : volume_info(target, read_only))
            out.wide(value);
        return out;
    }

    reply lookup(input in, u32 id, u8 op) {
        auto path = resolve_path(in.string());
        in.finish();
        const bool resolve = op == SSH_FXP_REALPATH;
        auto mode = op == SSH_FXP_LSTAT ? export_fs::access::inspect_link : export_fs::access::inspect;
        auto target = export_fs::open_file(root, path, mode);
        reply out(resolve ? SSH_FXP_NAME : SSH_FXP_ATTRS, id);
        if (resolve) {
            auto name = path == "." ? u8"/" : u8"/" + path.generic_u8string();
            out.number(1);
            out.string({reinterpret_cast<const char *>(name.data()), name.size()});
            out.string({});
        }
        out.attributes(target);
        return out;
    }

    // Resolve once. Even if a concurrent rename replaces the path, every
    // mutation and the returned snapshot refer to the same opened object.
    reply set_attributes(input in, u32 id, bool by_handle, bool snapshot = false, u32 options = 0) {
        if (read_only)
            throw failure{rpc::code::denied};
        auto target = in.string();
        attribute_change change(in, options);
        const bool resize = change.flags & rpc::attr_size;
        auto apply = [&](file &f, bool writable_handle) {
            if ((options & update::shrink_only) && change.size >= f.size())
                change.flags &= ~rpc::attr_size;
            apply_attributes(f, writable_handle, change.flags, change.options,
                             change.mode, change.atime, change.mtime, change.size);
            if (!snapshot)
                return status(id);
            reply out(SSH_FXP_EXTENDED_REPLY, id);
            out.attributes(f);
            return out;
        };
        if (by_handle) {
            auto &item = require_handle(files, str(target));
            const bool writable = item.access & rpc::write;
            if (resize && !writable)
                throw failure{rpc::code::denied};
            return apply(item.f, writable);
        }
        auto path = resolve_path(target);
        if (path.filename().empty() || path.filename() == ".")
            throw failure{rpc::code::denied};
        auto f = export_fs::open_file(root, path, resize ? export_fs::access::resize : export_fs::access::attributes);
        return apply(f, true);
    }

    reply mutate(input in, u8 op, u32 id, bool replace = false) {
        if (read_only)
            throw failure{rpc::code::denied};
        auto operand = [&] {
            auto path = resolve_path(in.string());
            if (path.filename().empty() || path.filename() == ".")
                throw failure{rpc::code::denied};
            return path.make_preferred();
        };
        auto path = operand();
        fs::path dest;
        if (op == SSH_FXP_RENAME)
            dest = operand();
        if (op == SSH_FXP_MKDIR && !native_rpc) {
            auto flags = in.number();
            if (flags == rpc::attr_mode)
                in.number();
            else if (flags)
                throw failure{rpc::code::unsupported};
        }
        in.finish();
        if (op == SSH_FXP_RENAME)
            export_fs::rename(root, path, dest, replace);
        else if (op == SSH_FXP_MKDIR)
            export_fs::mkdir(root, path);
        else
            export_fs::remove(root, path, op == SSH_FXP_RMDIR);
        return status(id);
    }

    reply readlink(input in, u32 id) {
        if (!supports_readlink())
            throw failure{rpc::code::unsupported};
        auto path = resolve_path(in.string());
        in.finish();
        auto target = read_link(root, path);
        if (!target)
            throw failure{rpc::code::unsupported};
        reply out(SSH_FXP_NAME, id);
        out.number(1);
        out.string(*target);
        out.string({});
        out.number(0);
        return out;
    }

    reply open_directory(input in, u32 id) {
        auto path = resolve_path(in.string());
        in.finish();
        check_capacity();
        auto h = export_fs::open_dir(root, path);
        auto key = std::to_string(++next);
        directories.try_emplace(key, std::move(h), exclude_tree && path == ".");
        reply out(SSH_FXP_HANDLE, id);
        out.string(key);
        return out;
    }

    reply read_directory(input in, u32 id) {
        auto key = in.string();
        in.finish();
        return require_handle(directories, str(key)).read(id, markers);
    }

    reply close(input in, u32 id) {
        auto key = str(in.string());
        in.finish();
        if (directories.erase(key))
            return status(id);
        auto node = files.extract(key);
        if (node.empty())
            throw failure{rpc::code::failure};
        node.mapped().f.close();
        return status(id);
    }

    reply fstat(input in, u32 id) {
        auto key = str(in.string());
        in.finish();
        reply out(SSH_FXP_ATTRS, id);
        if (auto dir = directories.find(key); dir != directories.end()) {
            out.attributes(dir->second.handle);
        } else {
            auto &item = require_handle(files, key);
            item.extent_hint = out.attributes(item.f);
        }
        return out;
    }

    reply read(input in, u32 id) {
        auto &item = file_for(in, rpc::read);
        auto offset = in.number<u64>();
        auto len = std::min(in.number(), max_packet - 9 - u32(markers));
        in.finish();
        reply out(SSH_FXP_DATA, id);
        constexpr auto payload = reply::body + sizeof(u32);
        // Read straight into the reply without zeroing the transfer block first.
        result<usize> received;
        out.data.resize_and_overwrite(payload + len + usize(markers), [&](char *dst, usize) noexcept {
            received = item.f.read(offset, {dst + payload, len});
            store_uint(dst + reply::body, u32(received.value_or(0)));
            return payload + received.value_or(0);
        });
        if (!received) throw std::system_error(received.error());
        const auto n = *received;
        if (!n && len)
            return status(id, rpc::code::eof);
        // A hint can suppress a size query, never assert EOF. Recheck the
        // same handle at the boundary so a later append stays visible.
        std::atomic_ref hint(item.extent_hint);
        if (!markers || !n || (n == len && offset + n < hint.load(std::memory_order_relaxed)))
            return out;
        auto extent = item.f.size();
        hint.store(extent, std::memory_order_relaxed);
        if (offset + n >= extent)
            out.data.push_back(1);
        return out;
    }

    reply write(input in, u32 id) {
        auto &item = file_for(in, rpc::write);
        auto offset = in.number<u64>();
        const auto length = in.number();
        auto data = in.take(length & ~snappy_flag);
        in.finish();
        if (length & snappy_flag) {
            if (!snappy)
                throw failure{rpc::code::malformed};
            if (decoded_write.empty())
                decoded_write.resize(transfer_block);
            const auto size = decompress_payload(data, decoded_write);
            if (!size)
                throw failure{rpc::code::malformed};
            data = str_view(decoded_write).substr(0, size);
        }
        item.f.write(offset, data, item.access & rpc::append);
        return status(id);
    }

    reply mounted(input in, u32 id) {
        const auto point = in.string();
        in.finish();
        if (!link.announce(point))
            throw failure{rpc::code::malformed};
        return reply(SSH_FXP_EXTENDED_REPLY, id);
    }

    reply watch(input in, u32 id) {
        auto name = in.string();
        auto remove = in.string();
        in.finish();
        if (!valid_export_path(name) || (!remove.empty() && !valid_export_path(remove)))
            throw failure{rpc::code::malformed};
        auto dir = export_fs::open_dir(root, resolve_path(name));
        watches->replace(std::move(dir), str(name), remove);
        return status(id);
    }

    reply match(input in, u32 id) {
        auto path = resolve_path(in.string());
        auto digest = in.string();
        in.finish();
        if (digest.size() != 32)
            throw failure{rpc::code::malformed};
        reply out(SSH_FXP_EXTENDED_REPLY, id);
        out.data.push_back(export_fs::match_sha256(root, path, digest) ? 1 : 0);
        return out;
    }

    reply extended(input in, u32 id) {
        auto ext = in.string();
        if (ext == mount_identity) return mounted(in, id);
        if (ext == update_stat && !read_only) {
            const auto options = in.number();
            return set_attributes(in, id, options & update::handle, true, options);
        }
        if (ext == limits_extension) {
            in.finish();
            reply out(SSH_FXP_EXTENDED_REPLY, id);
            out.wide(max_packet);
            out.wide(transfer_block);
            out.wide(transfer_block);
            out.wide(max_handles);
            return out;
        }
        if (ext == directory_watch && watches) return watch(in, id);
        if (ext == match_digest) return match(in, id);
        if (ext == statvfs_ext)
            return space(in, id);
        if (ext == realpath_stat)
            return lookup(in, id, SSH_FXP_REALPATH);
        if (ext == posix_rename)
            return mutate(in, SSH_FXP_RENAME, id, true);
        if (ext == open_stat)
            return open(in, id, true);
        if (ext == open_at) {
            auto &dir = require_handle(directories, str(in.string()));
            return open(in, id, true, &dir);
        }
        if (ext == fsync_ext)
            return sync_file(in, id);
        throw failure{rpc::code::unsupported};
    }

    reply sync_file(input in, u32 id) {
        auto &f = file_for(in, rpc::write).f;
        in.finish();
        f.sync();
        return status(id);
    }

    reply list(input in, u32 id) {
        auto path = resolve_path(in.string());
        in.finish();
        directory dir(export_fs::open_dir(root, path), exclude_tree && path == ".");
        for (;;) {
            auto out = dir.page(id, true);
            if (dir.exhausted) return out;
            out.send(link);
            page_bytes += out.data.size();
        }
    }

    reply request(input in, rpc::op op, u32 id) {
        switch (op) {
        case rpc::op::lookup:
            switch (rpc::lookup(in.number<u8>())) {
            case rpc::lookup::path: return lookup(in, id, SSH_FXP_STAT);
            case rpc::lookup::link: return lookup(in, id, SSH_FXP_LSTAT);
            case rpc::lookup::handle: return fstat(in, id);
            case rpc::lookup::canonical: return lookup(in, id, SSH_FXP_REALPATH);
            case rpc::lookup::target: return readlink(in, id);
            }
            break;
        case rpc::op::list: return list(in, id);
        case rpc::op::open: return open(in, id, true);
        case rpc::op::close: return close(in, id);
        case rpc::op::read: return read(in, id);
        case rpc::op::write: return write(in, id);
        case rpc::op::setattr: {
            auto options = in.number();
            return set_attributes(in, id, options & update::handle, true, options);
        }
        case rpc::op::remove:
        case rpc::op::rename: {
            auto flag = in.number<u8>();
            if (flag > 1) throw failure{rpc::code::malformed};
            if (op == rpc::op::rename) return mutate(in, SSH_FXP_RENAME, id, flag);
            return mutate(in, flag ? SSH_FXP_RMDIR : SSH_FXP_REMOVE, id);
        }
        case rpc::op::mounted: return mounted(in, id);
        case rpc::op::space: return space(in, id);
        case rpc::op::match: return match(in, id);
        case rpc::op::watch:
            if (!watches) throw failure{rpc::code::unsupported};
            return watch(in, id);
        case rpc::op::sync: return sync_file(in, id);
        default: break;
        }
        throw failure{rpc::code::malformed};
    }

    reply dispatch(input in, u8 op, u32 id) try {
        if (native_rpc) return request(in, rpc::op(op), id);
        switch (op) {
        case SSH_FXP_STAT:
        case SSH_FXP_LSTAT:
        case SSH_FXP_REALPATH: return lookup(in, id, op);
        case SSH_FXP_SETSTAT:
        case SSH_FXP_FSETSTAT: return set_attributes(in, id, op == SSH_FXP_FSETSTAT);
        case SSH_FXP_REMOVE:
        case SSH_FXP_RMDIR:
        case SSH_FXP_MKDIR:
        case SSH_FXP_RENAME: return mutate(in, op, id);
        case SSH_FXP_READLINK: return readlink(in, id);
        case SSH_FXP_OPENDIR: return open_directory(in, id);
        case SSH_FXP_READDIR: return read_directory(in, id);
        case SSH_FXP_OPEN: return open(in, id, false);
        case SSH_FXP_CLOSE: return close(in, id);
        case SSH_FXP_FSTAT: return fstat(in, id);
        case SSH_FXP_READ: return read(in, id);
        case SSH_FXP_WRITE: return write(in, id);
        case SSH_FXP_EXTENDED: return extended(in, id);
        default: throw failure{rpc::code::unsupported};
        }
    } catch (failure e) {
        return status(id, e.code);
    } catch (const std::system_error &e) {
        auto code = e.code();
        return status(id, code == std::errc::no_such_file_or_directory ? rpc::code::missing :
                          code == std::errc::file_exists ? rpc::code::exists :
                          code == std::errc::permission_denied ? rpc::code::denied : rpc::code::failure);
    }

    int run(source mode = source::local) {
        std::array<counters, 256> totals{};
        export_fs::parallel_reads reads;
        bool ready = false;
        str packet;
        u32 size;
        while (link.read(reinterpret_cast<char *>(&size), 4)) {
            size = byte_order<std::endian::big>(size);
            if (size < 5 || size > max_packet)
                return 1;
            packet.resize(size);
            if (!link.read(packet.data(), size))
                return 1;
            input in{packet};
            auto op = in.number<u8>();
            auto id = in.number();
            if (!ready) {
                if (op == u8(rpc::op::hello)) {
                    auto selector = in.string();
                    auto watch = in.number<u8>();
                    in.finish();
                    if (id != rpc::version || watch > 1 ||
                        (mode == source::reverse && selector != "peer") ||
                        (mode == source::local && !selector.empty()))
                        return 1;
                    reply ack(u8(rpc::result::ready), id);
                    auto paths = mode == source::direct ? select(selector) : str{};
                    ack.string(str(read_only ? "r" : "w") + (stats ? "1" : "0") +
                               export_host::host_name() + paths);
                    ack.number(watch && read_only && enable_watches());
                    ack.send(link);
                    native_rpc = markers = ready = true;
                    continue;
                }
                if (op != SSH_FXP_INIT || id < 3)
                    return 1;
                reply version(SSH_FXP_VERSION, 3);
                negotiate(in, version, mode);
                for (auto ext : {open_stat, open_at, fsync_ext, realpath_stat, posix_rename, match_digest, limits_extension}) {
                    version.string(ext);
                    version.string("1");
                }
                if (!read_only) {
                    version.string(update_stat);
                    version.string("1");
                }
                version.string(statvfs_ext);
                version.string("2");
                version.send(link);
                ready = true;
                continue;
            }
            auto *count = stats ? &totals[op] : nullptr;
            // An exported handle is a decimal u64. Never queue a large
            // malformed packet or retain a view into the next input frame.
            if (op == SSH_FXP_READ && in.data.size() <= 4 + 20 + 8 + 4) {
                reads.submit([this, body = str(in.data), id, count, size] {
                    dispatch(input{body}, SSH_FXP_READ, id).send(link, count, size, snappy);
                });
                continue;
            }
            reads.drain();
            dispatch(in, op, id).send(link, count, size, snappy);
        }
        reads.drain();
        if (stats) {
            totals[u8(rpc::op::list)].sent += page_bytes;
            for (size_t op = 0; op < totals.size(); ++op) {
                const auto &c = totals[op];
                if (c.requests)
                    std::clog << (native_rpc ? "rpc" : "sftp") << " op=" << op << " requests=" << c.requests
                              << " received=" << c.received << " sent=" << c.sent
                              << " errors=" << c.errors << '\n';
            }
        }
        watches.reset();
        return link.finish();
    }
};

// Registration and greeting use the same length-prefixed framing. Keep the
// prefix intact so the daemon's request can be forwarded verbatim.
str read_frame(export_link &link, u32 limit, str_view name) {
    str frame(sizeof(u32), 0);
    if (!link.read(frame.data(), sizeof(u32)))
        throw std::runtime_error("Missing " + str(name));
    const auto size = load_uint<u32>(frame.data());
    if (!size || size > limit)
        throw std::runtime_error("Invalid " + str(name) + " length");
    frame.resize(sizeof(u32) + size);
    if (!link.read(frame.data() + sizeof(u32), size))
        throw std::runtime_error("Incomplete " + str(name));
    return frame;
}

void register_mount(export_link &stream, export_link &peer) {
    auto request = read_frame(stream, 8192, "mount registration");
    char version{};
    if (!peer.read(&version, 1) || version != 1)
        throw std::runtime_error("Missing dial greeting");
    read_frame(peer, 69632, "dial greeting");
    peer.write(request);
}
} // namespace

int ssho::export_host::run(int argc, const char *const *argv) try {
    cxxopts::Options options("ssho-export", "Export a directory over SSH or stdio");
    options.add_options()("h,help", "Show help")
        ("root", "Local export directory", cxxopts::value<str>())
        ("read-only", "Disable writes and deletion")
        ("stats", "Report counters on stderr")
        ("exclude-mount-tree", "Hide mount and management directories")
        ("cwd", "Initial relative directory", cxxopts::value<str>())
        ("managed", "Stop when the daemon closes stdin");
    options.parse_positional({"root"});
    add_ssh_options(options);
    auto args = options.parse(argc, argv);
    if (args.count("help")) {
        std::cout << options.help() << '\n';
        return 0;
    }
    if (!args.unmatched().empty() || (argc > 1 && !args.count("root")))
        throw std::invalid_argument("Expected a local export root");
    const bool reverse = args.count("ssh-host");
    constexpr str_view stream_options[] = {"root", "read-only", "stats", "exclude-mount-tree", "cwd"};
    for (const auto &arg : args.arguments()) {
        if (args.count(arg.key()) > 1 && arg.key() != "known-hosts" && arg.key() != "identity-file")
            throw std::invalid_argument("Duplicate --" + arg.key());
        if (!reverse && !std::ranges::contains(stream_options, arg.key()))
            throw std::invalid_argument("Unexpected stream option --" + arg.key());
    }
    bool read_only = args["read-only"].as<bool>(), stats = args["stats"].as<bool>();
    bool exclude_tree = args["exclude-mount-tree"].as<bool>();
    fs::path cwd;
    if (args.count("cwd")) {
        try {
            cwd = relative_path(args["cwd"].as<str>()).lexically_normal();
        } catch (failure) {
            throw std::invalid_argument("Invalid working directory");
        }
    }
    if (cwd == ".")
        cwd.clear();
    if (exclude_tree && !cwd.empty())
        throw std::invalid_argument("Filtered exports require the root working directory");
    configure_stdio();
    std::ios::sync_with_stdio(false);
    std::cin.tie(nullptr);
    std::cout.exceptions(std::ios::badbit | std::ios::failbit);
    export_link stream;
    if (argc == 1) {
        session server{{}, true, {}, false, false, stream};
        return server.run(session::source::direct);
    }
    auto name = args["root"].as<str>();
    if (name.empty())
        throw std::invalid_argument("Empty export root");
    fs::path path(std::u8string_view(reinterpret_cast<const char8_t *>(name.data()), name.size()));
    auto root = fio::dir::open(path);
    if (!cwd.empty())
        export_fs::open_dir(root, cwd);
    if (!reverse) {
        session server{std::move(root), read_only, std::move(cwd), stats, exclude_tree, stream};
        return server.run();
    }
    ssh_options client;
    parse_ssh(client, args);
    client.reconnect = false;
    initialize_network();
    return with_ssh(client, [&](auto &, auto &, ssh_session ssh, bool &) {
        const bool managed = args["managed"].as<bool>();
        auto channel = execute(ssh, managed ? "ssho dial --stdio" : "ssho-mount");
        export_link peer(channel.get(), managed);
        if (managed)
            register_mount(stream, peer);
        session server{std::move(root), read_only, std::move(cwd), stats, exclude_tree, peer};
        return server.run(session::source::reverse);
    });
} catch (failure) {
    std::cerr << "Malformed SFTP request\n";
    return 1;
} catch (const std::exception &e) {
    std::cerr << e.what() << '\n';
    return 1;
}
