#pragma once

#include "fid_table.hpp"
#include "sfs_codec.hpp"
#include <algorithm>
#include <atomic>
#include <cstring>
#include <functional>

namespace ssho::export_server {
namespace msg = sfs::msg;

inline void validate(const sfs::msg::setattr &change) {
    const auto options = change.options, flags = change.flags;
    const auto omit = options & (update::omit_access | update::omit_write);
    const auto protection = options & (update::protect | update::unprotect);
    if ((options & ~update::mask) || omit == (update::omit_access | update::omit_write) ||
        (omit && !(flags & sfs::attr_times)) ||
        ((options & update::shrink_only) && (flags != sfs::attr_size || protection)) ||
        protection == (update::protect | update::unprotect) ||
        (protection && (flags & sfs::attr_mode)))
        throw failure{code::malformed};
    require(!(flags & ~sfs::snapshot_fields), code::unsupported);
    require(change.size <= INT64_MAX, code::failure);
}

inline attribute_update attributes_of(const msg::setattr &r) {
    attribute_update change{};
    if (r.flags & sfs::attr_size) change.size = r.size;
    if (r.flags & sfs::attr_mode) change.mode = r.mode;
    if (r.flags & sfs::attr_times) {
        if (!(r.options & update::omit_access)) change.atime = r.atime;
        if (!(r.options & update::omit_write)) change.mtime = r.mtime;
    }
    if (r.options & (update::protect | update::unprotect))
        change.read_only = bool(r.options & update::protect);
    change.shrink_only = r.options & update::shrink_only;
    return change;
}

struct lookup_result {
    opt<str> name;
    opt<fio::metadata> attributes;
};

struct reply {
    str data;
    // Reserve the frame prefix so a reply takes one stream write under the lock.
    static constexpr usize body = sfs::header_size;
    explicit reply(sfs::result type, str storage = {}) : data(std::move(storage)) {
        sfs::start_frame(data, u8(type));
    }
    u8 type() const { return u8(data[sfs::prefix_size]); }
    void add(const auto &value) { sfs::encode(data, value); }
    explicit reply(const lookup_result &result)
        : reply(result.name ? sfs::result::name : sfs::result::attrs) {
        if (result.name) add(*result.name);
        if (result.attributes) add(*result.attributes);
    }
    explicit reply(const fio::metadata &info) : reply(sfs::result::attrs) { add(info); }
    explicit reply(const walk_result &walk) : reply(sfs::result::walked) {
        add(u32(walk.steps.size()));
        for (auto id : walk.steps) add(id);
        if (walk.info) add(*walk.info);
    }
    explicit reply(bool match) : reply(sfs::result::extended) { add(u8(match)); }
    explicit reply(const arr<u64, 11> &space) : reply(sfs::result::extended) {
        for (auto value : space) add(value);
    }

    void compress() {
        thread_local str encoded;
        constexpr auto payload = body + sizeof(u32);
        const auto length = load_uint<u32>(data.data() + body);
        const auto bytes = str_view(data).substr(payload, length);
        if (compress_payload(bytes, encoded, payload)) {
            std::memcpy(encoded.data(), data.data(), body);
            store_uint(encoded.data() + body, snappy_flag | u32(encoded.size() - payload));
            encoded.append(data, payload + length); // Revision and optional EOF marker.
            data.swap(encoded);
        }
    }

    str_view frame(u32 id) {
        sfs::finish_frame(data, id);
        return data;
    }
};

inline reply status(u32 value = code::ok) {
    reply out(sfs::result::status);
    out.add(value);
    return out;
}

// Owned by one request. Produce another bounded frame only after the
// transport has accepted the preceding one. A thrown error ends the stream.
using reply_stream = std::move_only_function<reply()>;

template<class Next, class Encode>
reply_stream records(Next next, Encode encode) {
    return [next = std::move(next), encode]() mutable {
        reply out(sfs::result::chunk);
        out.add(u32{});
        u32 count{};
        while (out.data.size() < transfer_block) {
            auto record = next();
            if (!record) {
                out.data[sfs::prefix_size] = char(sfs::result::end);
                break;
            }
            encode(out, *record);
            ++count;
        }
        store_uint(out.data.data() + reply::body, count);
        return out;
    };
}

struct directory {
    fio::dir handle;
    directory_cursor cursor;

    directory(fio::dir h, bool filter)
        : handle(std::move(h)), cursor(handle, filter) {}

    auto operator()() { return cursor.next(); }
};

struct sfs_session {
    export_tree tree;
    fid_table fids{tree};
    bool leases{};
    u64 revision{1};

    // Delay the acknowledgement of a contending mutation until outstanding
    // read grants expire. The transport schedules the timer on its executor.
    bool wait_for_lease{};
    void mutate(const fio::read_claim &claim) {
        ++revision;
        wait_for_lease = !claim.owned();
    }

    sfs_session() = default;
    sfs_session(fio::dir root, bool ro, fs::path initial, bool exclude)
        : tree(std::move(root), ro, std::move(initial), exclude) {}

    walk_result walk(msg::walk request) {
        return fids.walk(request.base, request.newfid, request.path);
    }

    template<class M> void authorize(const M &request) {
        // OPEN may piggyback a close even when the new open is denied.
        if constexpr (std::same_as<M, msg::openat>) {
            if (request.release) {
                require(tree.read_only && request.release != request.base, code::failure);
                fids.close(request.release);
            }
        }
        require(!tree.read_only || !request.needs_write(), code::denied);
    }

    reply openat(msg::openat request) {
        fids.check_new(request.newfid);
        if (request.flags & sfs::prefetch)
            require((tree.read_only || leases) && request.flags == (sfs::read | sfs::prefetch));
        auto loc = fids.resolve(request.base, request.path);
        const bool prefetch = request.flags & sfs::prefetch;
        const auto flags = request.flags & ~sfs::prefetch;
        const auto create = creation_mode(flags);
        static_assert(sfs::read == fio::access::read && sfs::write == fio::access::write &&
                      sfs::append == fio::access::append);
        require(!request.path.empty() || create == fio::creation::open_existing);
        auto rights = flags & fio::access::data;
        auto f = request.path.empty() ? fio::reopen(loc.base, rights)
                                      : fio::open_file(loc.base, loc.name, rights, create, (request.mode & 0200) != 0);
        auto claim = tree.read_only ? nullptr : fids.claim_for(f);
        if (flags & sfs::truncate) {
            mutate(*claim);
            f.resize(0);
        }
        reply out(sfs::result::attrs);
        const auto st = f.stat();
        out.add(st);
        const auto extent = st.size;
        const bool granted = prefetch && (tree.read_only || claim->available());
        if (leases) out.add(granted ? revision : 0);
        if (granted && extent && extent <= sfs::inline_limit && (st.mode & 0170000) == 0100000) {
            // A failed or short speculative read must not change OPEN semantics.
            const auto base = out.data.size();
            out.data.resize_and_overwrite(base + extent, [&](char *dst, usize) noexcept {
                auto n = f.read(0, {dst + base, usize(extent)});
                return n && *n == extent ? base + usize(extent) : base;
            });
        }
        fids.bind(request.newfid, loc.scope, open_file{std::move(f), std::move(claim), extent});
        return out;
    }

    arr<u64, 11> statfs(msg::statfs request) {
        return volume_info(fids.descriptor(request.handle), tree.read_only);
    }

    static fio::metadata synthetic(str_view name) {
        return {0, 0040555, 0, 0, {0x80, 0, u64(std::hash<str_view>{}(name))}};
    }

    lookup_result getattr(msg::getattr request) {
        const auto mode = sfs::view(request.mode);
        require(mode <= sfs::view::target);
        if (request.path.empty() && !tree.roots.contains(request.base))
            return {{}, fids.stat(request.base)};
        const bool canonical = mode == sfs::view::canonical;
        if (tree.children(request.base, request.path)) {
            const auto name = request.path.empty() ? str_view("/") : request.path;
            return {canonical ? opt<str>(name) : std::nullopt, synthetic(name)};
        }
        auto loc = fids.resolve(request.base, request.path);
        if (mode == sfs::view::target) {
            require(supports_readlink(), code::unsupported);
            auto target = read_link(loc.base, loc.name);
            require(target.has_value(), code::unsupported);
            return {std::move(target), {}};
        }
        auto access = mode == sfs::view::link ? fio::access::inspect_link : fio::access::inspect;
        auto target = fio::open_file(loc.base, loc.name, access);
        if (!canonical) return {{}, target.stat()};
        auto name = mount_relative_name(loc.name);
        if (loc.scope->platform) {
            if (!loc.scope->drives.empty()) name = str("/") + str(request.path);
            else if (loc.scope->name != "/")
                name = name == "/" ? loc.scope->name : loc.scope->name + name;
        }
        return {std::move(name), target.stat()};
    }

    // Resolve once. Even if a concurrent rename replaces the path, every
    // mutation and the returned snapshot refer to the same opened object.
    fio::metadata setattr(const msg::setattr &request) {
        const auto change = attributes_of(request);
        auto apply = [&](const fio::file &f, const auto &claim) {
            if (change.size) mutate(*claim);
            f.setattr(change);
            return f.stat();
        };
        if (request.path.empty() && fids.is_open(request.base)) {
            auto &item = fids.file_for(request.base);
            return apply(item.f, item.claim);
        }
        auto mode = change.size ? fio::access::resize : fio::access::attributes;
        auto loc = request.path.empty() ? fids.resolve(request.base, {}) : fids.entry(request.base, request.path);
        auto f = request.path.empty() ? fio::reopen(loc.base, mode) : fio::open_file(loc.base, loc.name, mode);
        return apply(f, change.size ? fids.claim_for(f) : nullptr);
    }

    fio::metadata mkdir(msg::mkdir request) {
        auto loc = fids.entry(request.base, request.path);
        return export_fs::mkdir(loc.base, loc.name, request.mode);
    }

    void unlinkat(msg::unlinkat request) {
        require(request.directory <= 1);
        auto loc = fids.entry(request.base, request.path);
        export_fs::remove(loc.base, loc.name, request.directory);
    }

    void renameat(msg::renameat request) {
        require(request.replace <= 1);
        auto from = fids.entry(request.source, request.from);
        auto to = fids.entry(request.dest, request.to);
        require(from.scope == to.scope, code::denied);
        export_fs::rename(from.base, from.name, to.base, to.name, request.replace);
    }

    reply lock(msg::lock request) {
        auto type = lock_type(request.type);
        require(type <= lock_type::unlock && request.start <= INT64_MAX &&
                request.length <= u64(INT64_MAX) - request.start);
        auto &file = fids.file_for(request.handle).f;
        if (type != lock_type::unlock)
            require(file.can(type == lock_type::shared ? fio::access::read : fio::access::write), code::denied);
        reply out(sfs::result::locked);
        out.add(u8(!file.try_lock(type, request.start, request.length)));
        return out;
    }

    void clunk(msg::clunk request) { fids.clunk(request.handle); }

    reply read(msg::read request, str storage) {
        auto [handle, offset, length] = request;
        auto &item = fids.file_for(handle);
        auto len = std::min(length, transfer_block);
        reply out(sfs::result::data, std::move(storage));
        constexpr auto payload = reply::body + sizeof(u32);
        // Read straight into the reply without zeroing the transfer block first.
        expected<usize> received;
        const auto trailer = (leases ? sizeof(u64) : 0) + 1; // Revision and optional EOF.
        out.data.resize_and_overwrite(payload + len + trailer, [&](char *dst, usize) noexcept {
            received = item.f.read(offset, {dst + payload, len});
            store_uint(dst + reply::body, u32(received.value_or(0)));
            return payload + received.value_or(0);
        });
        if (!received) throw std::system_error(received.error());
        const auto n = *received;
        if (!n && len)
            return status(code::eof);
        if (leases) out.add(len <= read_limit && item.claim->available() ? revision : 0);
        // A hint can suppress a size query, never assert EOF. Recheck the
        // same handle at the boundary so a later append stays visible.
        std::atomic_ref hint(item.extent_hint);
        if (!n || (n == len && offset + n < hint.load(std::memory_order_relaxed)))
            return out;
        auto extent = item.f.size();
        hint.store(extent, std::memory_order_relaxed);
        if (offset + n >= extent)
            out.data.push_back(1);
        return out;
    }

    void write(msg::write request) {
        auto &item = fids.file_for(request.handle);
        mutate(*item.claim);
        item.f.write(request.offset, request.data.bytes);
    }

    bool match(msg::match request) {
        auto loc = fids.resolve(request.base, request.path);
        require(request.digest.size() == 32);
        return export_fs::match_sha256(loc.base, loc.name, request.digest);
    }

    void fsync(msg::fsync request) { fids.file_for(request.handle).f.sync(); }

    reply_stream readdir(msg::readdir request) {
        auto encode = [](reply &out, const directory_entry &entry) {
            out.add(entry.name);
            out.add(entry.info);
        };
        if (auto entries = tree.children(request.base, request.path)) {
            auto prefix = request.path.empty() || request.path == "/" ? str("/") : str(request.path) + "/";
            return records([this, prefix = std::move(prefix), names = vec<str>(entries->begin(), entries->end()),
                            i = usize{}]() mutable -> opt<directory_entry> {
                if (i == names.size()) return {};
                auto &name = names[i++];
                auto full = prefix + name;
                for (auto &[id, root] : tree.roots)
                    if (root.name == full) return directory_entry{name, root.handle.stat()};
                return directory_entry{name, synthetic(full)};
            }, encode);
        }
        auto loc = fids.resolve(request.base, request.path);
        return records(directory(fio::open_dir(loc.base, loc.name), loc.filter_root), encode);
    }
};

} // namespace ssho::export_server
