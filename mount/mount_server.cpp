#include "probes.hpp"
#include "profile.hpp"
#include "byte_order.hpp"
#include "export_host.hpp"
#include "export_packet.hpp"
#include <boost/capy/ex/async_event.hpp>
#include <boost/capy/ex/async_mutex.hpp>
#include <boost/capy/ex/run.hpp>
#include <boost/capy/ex/thread_pool.hpp>
#include "export_watch.hpp"
#include "fs_rpc.hpp"
#include "mount_link.hpp"
#include "mount_protocol.hpp"
#include "snappy_frame.hpp"
#include "ssh_client.hpp"
#include <algorithm>
#include <atomic>
#include <bit>
#include <filesystem>
#include <iostream>
#include <memory>
#include <set>
#include <stdexcept>
#include <thread>

namespace {
using namespace ssho;
using namespace ssho::export_server;
using fio::file;
constexpr u32 max_handles = 1024;
constexpr u32 max_packet = rpc::max_frame;
struct directory {
    fio::dir handle;
    directory_cursor cursor;

    directory(fio::dir h, bool filter)
        : handle(std::move(h)), cursor(handle, filter) {}

    reply page(u32 id) {
        reply out(u8(rpc::result::page), id);
        constexpr auto limit = transfer_block;
        out.number(0);
        u32 count{};
        while (out.data.size() < limit) {
            auto entry = cursor.next();
            if (!entry) {
                out.data[reply::prefix] = char(rpc::result::last);
                break;
            }
            out.string(entry->name);
            out.attributes(entry->size, entry->mode, entry->atime, entry->mtime);
            ++count;
        }
        out.set_count(count);
        return out;
    }
};

task<void> register_mount(export_link &);

struct session {
    fio::dir base;
    bool read_only;
    fs::path cwd;
    bool exclude_tree;
    export_link &link;
    drive_roots drives{};
    bool snappy{}, leases{};
    u64 revision{1};

    // File identity spans independent exporters. A contending writer signals
    // the owner, then withholds completion until any earlier grant has expired.
    struct mutation_guard {
        const fio::read_claim &claim;
        mutation_guard(session &server, const fio::read_claim &c) : claim(c) { ++server.revision; }
        ~mutation_guard() {
            if (!claim.owned()) std::this_thread::sleep_for(read_lease);
        }
    };
    str decoded_write;
    box<export_fs::directory_watches> watches;

    // Only a direct SSH export can opt into a shared namespace. The map
    // holds confined directory handles, never a handle to a synthetic ancestor.
    std::map<str, selected_root> scopes;

    static str visible_root(const selected_root &root) {
        auto name = root.name;
        if (str_view(root.platform) == "windows" && name.size() >= 3 && name[2] == ':') {
            name[1] = char(name[1] | 32);
            name.erase(2, 1);
        }
        return name;
    }

    selected_root *scope_for(str_view name) {
        selected_root *best{};
        for (auto &[key, scope] : scopes) {
            const auto &root = scope.name;
            if (root != "/" && name != root &&
                !(name.starts_with(root) && name[root.size()] == '/')) continue;
            if (!best || root.size() > best->name.size()) best = &scope;
        }
        return best;
    }

    // A missing path is a directory only if it leads to an active grant.
    opt<std::set<str>> children(str_view name) {
        if (scopes.empty()) return {};
        if (!valid_export_path(name)) throw failure{rpc::code::denied};
        if (auto root = scope_for(name)) {
            if (name != "/" || root->drives.empty()) return {};
        }
        std::set<str> names;
        const str prefix = name == "/" ? "/" : str(name) + "/";
        for (const auto &[key, scope] : scopes) {
            if (name == "/")
                for (const auto &[drive, handle] : scope.drives) names.emplace(1, drive);
            if (scope.name.starts_with(prefix) && scope.name.size() > prefix.size()) {
                auto rest = str_view(scope.name).substr(prefix.size());
                names.emplace(rest.substr(0, rest.find('/')));
            }
        }
        if (names.empty()) throw failure{rpc::code::missing};
        return names;
    }

    str select(str_view request) {
        str key;
        if (request.starts_with("S") && request.size() > 10) {
            key = request.substr(1, 8);
            request.remove_prefix(9);
        }
        if (request.empty() || (request.front() != 'r' && request.front() != 'w') ||
            !valid_mount_root(request.substr(1)))
            throw std::invalid_argument("Invalid mount root");
        read_only = request.front() == 'r';
        auto home = export_host::login_home();
        auto selected = select_root(request.substr(1), home);
        auto login = wire_path(home);
        if (!valid_resolved_root(login) || !valid_resolved_root(selected.name))
            throw std::runtime_error("Invalid export directory");
        auto description = str("\n") + selected.platform + "\n" + login + "\n" + selected.name;
        if (key.empty()) {
            base = std::move(selected.handle);
            drives = std::move(selected.drives);
        } else {
            selected.name = visible_root(selected);
            scopes.emplace(key, std::move(selected));
        }
        return description;
    }

    enum class source { local, direct, reverse };

    bool enable_watches() {
        try {
            watches = std::make_unique<export_fs::directory_watches>(link.context);
        } catch (const std::system_error &) {
            return false; // Advisory only. Normal TTL caching still works.
        }
        return true;
    }

    struct location {
        const fio::dir &root;
        fs::path path;
    };

    location resolve_path(str_view name) {
        if (!scopes.empty()) {
            if (!valid_export_path(name)) throw failure{rpc::code::denied};
            auto root = scope_for(name);
            if (!root) throw failure{rpc::code::missing};
            if (!root->drives.empty()) {
                if (name.size() < 2 || (name.size() > 2 && name[2] != '/'))
                    throw failure{rpc::code::missing};
                auto it = root->drives.find(name[1]);
                if (it == root->drives.end()) throw failure{rpc::code::missing};
                if (!it->second) it->second.emplace(fio::dir::open(str{it->first, ':', '/'}));
                return {*it->second, relative_path(name.substr(2))};
            }
            return {root->handle, relative_path(name.substr(root->name.size()))};
        }
        if (!drives.empty()) {
            if (name.size() < 3 || name[0] != '/' || name[2] != ':' ||
                (name.size() > 3 && name[3] != '/'))
                throw failure{rpc::code::missing};
            auto it = drives.find(char(name[1] | 32));
            if (it == drives.end())
                throw failure{rpc::code::missing};
            auto path = relative_path(name.substr(3));
            if (!it->second)
                it->second.emplace(fio::dir::open(str{it->first, ':', '/'}));
            return {*it->second, std::move(path)};
        }
        auto path = relative_path(name);
        if (!cwd.empty() && !name.starts_with('/'))
            path = path == "." ? cwd : cwd / path;
        if (exclude_tree) {
            const auto first = *path.begin();
            if (management_name(first))
                throw failure{rpc::code::denied};
            // Reject DOS aliases of hidden root entries.
            if (management_alias(first))
                throw failure{rpc::code::denied};
        }
        return {base, std::move(path)};
    }

    struct entry {
        file f;
        u32 access;
        std::shared_ptr<fio::read_claim> claim;
        alignas(std::atomic_ref<u64>::required_alignment) u64 extent_hint{};
        const selected_root *scope{};
    };
    // Only the stream owner inserts or removes handles, between read groups.
    hash_map<u64, entry> files;
    u64 next = 0;

    // Multiple opens and hard links in this session share a single claim.
    // No registry outlives the last handle. Only the stream owner opens files.
    std::shared_ptr<fio::read_claim> claim_for(const file &f, bool writing) {
        if (read_only) return {};
        auto key = f.identity();
        for (const auto &[id, item] : files)
            if (item.claim->key == key && item.claim->owned()) return item.claim;
        return std::make_shared<fio::read_claim>(key, writing);
    }

    entry &require_handle(u64 key) {
        auto it = files.find(key);
        if (it == files.end())
            throw failure{rpc::code::failure};
        return it->second;
    }

    entry &file_for(input &in, u32 permission) {
        auto &item = require_handle(in.number<u64>());
        if (!(item.access & permission))
            throw failure{rpc::code::denied};
        return item;
    }

    void check_capacity() const {
        if (files.size() >= max_handles)
            throw failure{rpc::code::failure};
    }

    reply open(input in, u32 id) {
        auto flags = in.number();
        if (flags == rpc::directory)
            return mutate(in, mutation::mkdir, id);
        const bool prefetch = (read_only || leases) && flags == (rpc::read | rpc::prefetch);
        if (prefetch) flags = rpc::read;
        bool writable_on_create = (in.number() & 0200) != 0;
        auto name = in.string();
        const auto release = prefetch ? in.number<u64>() : 0;
        in.finish();
        if (release && (!read_only || !files.erase(release))) throw failure{rpc::code::failure};
        auto [root, path] = resolve_path(name);
        const bool write = flags & rpc::write;
        if (write && read_only)
            throw failure{rpc::code::denied};
        const auto create = creation_mode(flags);
        check_capacity();
        auto access = write ? export_fs::access::write : export_fs::access::read;
        auto f = export_fs::open_file(root, path, access, create, writable_on_create);
        auto claim = claim_for(f, write);
        if (flags & rpc::truncate) {
            mutation_guard guard(*this, *claim);
            f.resize(0);
        }
        const auto key = ++next;
        reply out(u8(rpc::result::extended), id);
        out.wide(key);
        const auto st = f.stat();
        out.attributes(st.size, st.mode, st.atime, st.mtime);
        const auto extent = st.size;
        const bool grant = prefetch && (read_only || claim->available());
        if (leases) out.wide(grant ? revision : 0);
        if (grant && extent && extent <= rpc::inline_limit && (st.mode & 0170000) == 0100000) {
            // A failed or short speculative read must not change OPEN semantics.
            const auto base = out.data.size();
            out.data.resize_and_overwrite(base + extent, [&](char *dst, usize) noexcept {
                auto n = f.read(0, {dst + base, usize(extent)});
                return n && *n == extent ? base + usize(extent) : base;
            });
        }
        files.emplace(key, entry{std::move(f), flags, std::move(claim), extent, scope_for(name)});
        return out;
    }

    reply space(input in, u32 id) {
        auto name = in.string();
        in.finish();
        auto [root, path] = !scopes.empty() && name == "/" ? location{scopes.begin()->second.handle, "."} :
            !drives.empty() && name == "/" ? location{base, "."} : resolve_path(name);
        auto target = export_fs::open_file(root, path, export_fs::access::inspect);
        reply out(u8(rpc::result::extended), id);
        for (auto value : volume_info(target, read_only))
            out.wide(value);
        return out;
    }

    reply lookup(input in, u32 id, rpc::lookup op) {
        auto wire = in.string();
        in.finish();
        const bool resolve = op == rpc::lookup::canonical;
        reply out(resolve ? u8(rpc::result::name) : u8(rpc::result::attrs), id);
        if (children(wire) || (!drives.empty() && wire == "/")) {
            if (resolve) out.string(wire);
            out.attributes(0, 0040555, 0, 0);
            return out;
        }
        auto [root, path] = resolve_path(wire);
        auto mode = op == rpc::lookup::link ? export_fs::access::inspect_link : export_fs::access::inspect;
        auto target = export_fs::open_file(root, path, mode);
        if (resolve && !scopes.empty()) out.string(wire);
        else if (resolve) {
            str name = drives.empty() ? "" : str(wire.substr(0, 3));
            if (path != ".") {
                auto bytes = path.generic_u8string();
                name += '/';
                name.append(reinterpret_cast<const char *>(bytes.data()), bytes.size());
            }
            out.string(name.empty() ? "/" : name);
        }
        out.attributes(target);
        return out;
    }

    // Resolve once. Even if a concurrent rename replaces the path, every
    // mutation and the returned snapshot refer to the same opened object.
    reply set_attributes(input in, u32 id, bool by_handle, u32 options) {
        if (read_only)
            throw failure{rpc::code::denied};
        auto key = by_handle ? in.number<u64>() : 0;
        auto target = by_handle ? str_view{} : in.string();
        attribute_change change(in, options);
        const bool resize = change.flags & rpc::attr_size;
        auto apply = [&](file &f, bool writable_handle) {
            if ((options & update::shrink_only) && change.size >= f.size())
                change.flags &= ~rpc::attr_size;
            apply_attributes(f, writable_handle, change.flags, change.options,
                             change.mode, change.atime, change.mtime, change.size);
            reply out(u8(rpc::result::extended), id);
            out.attributes(f);
            return out;
        };
        if (by_handle) {
            auto &item = require_handle(key);
            const bool writable = item.access & rpc::write;
            if (resize && !writable)
                throw failure{rpc::code::denied};
            if (!resize) return apply(item.f, writable);
            mutation_guard guard(*this, *item.claim);
            return apply(item.f, writable);
        }
        auto [root, path] = resolve_path(target);
        if (path.filename().empty() || path.filename() == ".")
            throw failure{rpc::code::denied};
        auto f = export_fs::open_file(root, path, resize ? export_fs::access::resize : export_fs::access::attributes);
        if (!resize) return apply(f, true);
        auto claim = claim_for(f, true);
        mutation_guard guard(*this, *claim);
        return apply(f, true);
    }

    enum class mutation { mkdir, rename, rmdir, remove };
    reply mutate(input in, mutation op, u32 id, bool replace = false) {
        if (read_only)
            throw failure{rpc::code::denied};
        auto operand = [&] {
            auto [root, path] = resolve_path(in.string());
            if (path.filename().empty() || path.filename() == ".")
                throw failure{rpc::code::denied};
            path.make_preferred();
            return location{root, std::move(path)};
        };
        auto [root, path] = operand();
        fs::path dest;
        if (op == mutation::rename) {
            auto target = operand();
            if (&target.root != &root)
                throw failure{rpc::code::denied};
            dest = std::move(target.path);
        }
        in.finish();
        if (op == mutation::rename)
            export_fs::rename(root, path, dest, replace);
        else if (op == mutation::mkdir)
            export_fs::mkdir(root, path);
        else
            export_fs::remove(root, path, op == mutation::rmdir);
        return status(id);
    }

    reply readlink(input in, u32 id) {
        if (!supports_readlink())
            throw failure{rpc::code::unsupported};
        auto [root, path] = resolve_path(in.string());
        in.finish();
        auto target = read_link(root, path);
        if (!target)
            throw failure{rpc::code::unsupported};
        reply out(u8(rpc::result::name), id);
        out.string(*target);
        return out;
    }

    reply close(input in, u32 id) {
        auto key = in.number<u64>();
        in.finish();
        auto node = files.extract(key);
        if (node.empty())
            throw failure{rpc::code::failure};
        node.mapped().f.close();
        return status(id);
    }

    reply fstat(input in, u32 id) {
        auto key = in.number<u64>();
        in.finish();
        reply out(u8(rpc::result::attrs), id);
        auto &item = require_handle(key);
        std::atomic_ref(item.extent_hint).store(out.attributes(item.f), std::memory_order_relaxed);
        return out;
    }

    reply read(input in, u32 id, str storage) {
        auto &item = file_for(in, rpc::read);
        auto offset = in.number<u64>();
        auto len = std::min(in.number(), transfer_block);
        in.finish();
        reply out(u8(rpc::result::data), id, std::move(storage));
        constexpr auto payload = reply::body + sizeof(u32);
        // Read straight into the reply without zeroing the transfer block first.
        result<usize> received;
        const auto trailer = (leases ? sizeof(u64) : 0) + 1; // Revision and optional EOF.
        out.data.resize_and_overwrite(payload + len + trailer, [&](char *dst, usize) noexcept {
            received = item.f.read(offset, {dst + payload, len});
            store_uint(dst + reply::body, u32(received.value_or(0)));
            return payload + received.value_or(0);
        });
        if (!received) throw std::system_error(received.error());
        const auto n = *received;
        if (!n && len)
            return status(id, rpc::code::eof);
        if (leases) out.wide(len <= read_limit && item.claim->available() ? revision : 0);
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
        if (data.size() > transfer_block) throw failure{rpc::code::malformed};
        mutation_guard guard(*this, *item.claim);
        item.f.write(offset, data, item.access & rpc::append);
        return status(id);
    }

    reply change_scope(input in, u32 id) {
        auto key = str(in.string());
        auto path = in.string();
        in.finish();
        if (scopes.empty() || key.size() != 8) throw failure{rpc::code::denied};
        reply out(u8(rpc::result::extended), id);
        if (path.empty()) {
            auto it = scopes.find(key);
            if (it == scopes.end() || scopes.size() == 1) throw failure{rpc::code::denied};
            for (auto f = files.begin(); f != files.end();) {
                if (f->second.scope == &it->second) f = files.erase(f);
                else ++f;
            }
            scopes.erase(it);
            out.string("");
        } else {
            if (!valid_mount_root(path) || scopes.contains(key) || scopes.size() >= 256)
                throw failure{rpc::code::denied};
            try {
                auto selected = select_root(path, export_host::login_home());
                if (!valid_resolved_root(selected.name)) throw failure{rpc::code::denied};
                out.string(selected.name);
                selected.name = visible_root(selected);
                scopes.emplace(key, std::move(selected));
            } catch (const std::invalid_argument &) {
                throw failure{rpc::code::denied};
            }
        }
        return out;
    }

    reply mounted(input in, u32 id) {
        const auto point = in.string();
        in.finish();
        if (!link.announce(point))
            throw failure{rpc::code::malformed};
        return reply(u8(rpc::result::extended), id);
    }

    reply watch(input in, u32 id) {
        auto name = in.string();
        auto remove = in.string();
        in.finish();
        if (!valid_export_path(name) || (!remove.empty() && !valid_export_path(remove)))
            throw failure{rpc::code::malformed};
        auto [root, path] = resolve_path(name);
        auto dir = export_fs::open_dir(root, path);
        watches->replace(std::move(dir), str(name), remove);
        return status(id);
    }

    reply match(input in, u32 id) {
        auto [root, path] = resolve_path(in.string());
        auto digest = in.string();
        in.finish();
        if (digest.size() != 32)
            throw failure{rpc::code::malformed};
        reply out(u8(rpc::result::extended), id);
        out.data.push_back(export_fs::match_sha256(root, path, digest) ? 1 : 0);
        return out;
    }

    reply sync_file(input in, u32 id) {
        auto &f = file_for(in, rpc::write).f;
        in.finish();
        f.sync();
        return status(id);
    }

    opt<directory> listing;

    reply list(input in, u32 id) {
        if (listing) return listing->page(id);
        auto name = in.string();
        in.finish();
        if (auto entries = children(name)) {
            reply out(u8(rpc::result::last), id);
            out.number(u32(entries->size()));
            for (const auto &child : *entries) {
                out.string(child);
                out.attributes(0, 0040555, 0, 0);
            }
            return out;
        }
        if (!drives.empty() && name == "/") {
            reply out(u8(rpc::result::last), id);
            out.number(u32(drives.size()));
            for (const auto &[letter, handle] : drives) {
                out.string(str{letter, ':'});
                out.attributes(0, 0040755, 0, 0);
            }
            return out;
        }
        auto [root, path] = resolve_path(name);
        listing.emplace(export_fs::open_dir(root, path), exclude_tree && path == ".");
        return listing->page(id);
    }

    reply dispatch(input in, rpc::op op, u32 id, str storage = {}) try {
        SSHO_ZONE("Mount dispatch", op);
        switch (op) {
        case rpc::op::lookup:
            switch (rpc::lookup(in.number<u8>())) {
            case rpc::lookup::path: return lookup(in, id, rpc::lookup::path);
            case rpc::lookup::link: return lookup(in, id, rpc::lookup::link);
            case rpc::lookup::handle: return fstat(in, id);
            case rpc::lookup::canonical: return lookup(in, id, rpc::lookup::canonical);
            case rpc::lookup::target: return readlink(in, id);
            }
            break;
        case rpc::op::list: return list(in, id);
        case rpc::op::open: return open(in, id);
        case rpc::op::close: return close(in, id);
        case rpc::op::read: {
            auto out = read(in, id, std::move(storage));
            if (snappy && out.type() == u8(rpc::result::data)) out.compress();
            return out;
        }
        case rpc::op::write: return write(in, id);
        case rpc::op::setattr: {
            auto options = in.number();
            return set_attributes(in, id, options & update::handle, options);
        }
        case rpc::op::remove:
        case rpc::op::rename: {
            auto flag = in.number<u8>();
            if (flag > 1) throw failure{rpc::code::malformed};
            if (op == rpc::op::rename) return mutate(in, mutation::rename, id, flag);
            return mutate(in, flag ? mutation::rmdir : mutation::remove, id);
        }
        case rpc::op::scope: return change_scope(in, id);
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
    } catch (failure e) {
        return status(id, e.code);
    } catch (const std::system_error &e) {
        auto code = e.code();
        return status(id, code == std::errc::no_such_file_or_directory ? rpc::code::missing :
                          code == std::errc::file_exists ? rpc::code::exists :
                          code == std::errc::permission_denied ? rpc::code::denied : rpc::code::failure);
    }

    std::stop_source stop;
    std::exception_ptr failure_reason;

    task<void> notify() {
        for (;;) {
            auto batch = co_await watches->next();
            if (batch.reset) batch.paths = {str{}};
            for (const auto &dir : batch.paths) {
                reply event(directory_change, 0);
                event.string(dir);
                co_await link.write(event.frame());
            }
        }
    }

    // Charge a full block until the last byte is written. A slow peer bounds
    // both disk work and queued replies to one 2 MiB window.
    static constexpr usize slots = (2 << 20) / transfer_block;
    opt<capy::thread_pool> disk;
    capy::async_mutex bulk_writer;
    vec<str> buffers;
    usize active{};
    capy::async_event progress;

    task<reply> disk_read(str_view body, u32 id, str storage) {
        co_return dispatch(input{body}, rpc::op::read, id, std::move(storage));
    }

    task<void> bulk(str body, u32 id) {
        str storage;
        if (!buffers.empty()) {
            storage = std::move(buffers.back());
            buffers.pop_back();
        }
        auto out = co_await capy::run(disk->get_executor())(disk_read(body, id, std::move(storage)));
        // At most one bulk writer can queue at the shared output. A lookup
        // or notification can then pass the rest of a completed read batch.
        auto [ec] = co_await bulk_writer.lock();
        if (ec) throw std::system_error(ec);
        capy::async_mutex::lock_guard lock(&bulk_writer);
        co_await link.write(out.frame());
        SSHO_PROBE(end, exporter, rpc::op::read, id, out.data.size());
        if (out.type() == u8(rpc::result::data)) buffers.push_back(std::move(out.data));
    }

    void finish(std::exception_ptr error) noexcept {
        if (error && !stop.stop_requested()) failure_reason = error;
        stop.request_stop();
    }

    // The request loop, watch and control monitor share a session lifetime.
    auto launch() {
        return capy::run_async(link.context.get_executor(), stop.get_token(),
            [this](std::exception_ptr error = {}) noexcept { finish(error); });
    }

    void submit(str_view body, u32 id) {
        if (!disk)
            disk.emplace(std::clamp<unsigned>(std::thread::hardware_concurrency(), 2, slots));
        ++active;
        capy::run_async(link.context.get_executor(), stop.get_token(),
            [this](std::exception_ptr error = {}) noexcept {
                if (error) finish(error);
                --active;
                progress.set();
            })(bulk(str(body), id));
    }

    task<void> drain(usize limit = 0) {
        while (active > limit) {
            progress.clear();
            auto [ec] = co_await progress.wait();
            if (ec) throw std::system_error(ec);
        }
    }

    reply hello(input in, u8 op, u32 id, source mode) {
        if (op != u8(rpc::op::hello) || id != rpc::version) throw failure{rpc::code::malformed};
        auto selector = in.string();
        auto features = in.number<u8>();
        in.finish();
        if (features > 7 || (mode == source::reverse && selector != "peer") ||
            (mode == source::local && !selector.empty() && selector != "peer"))
            throw failure{rpc::code::malformed};
        reply ack(u8(rpc::result::ready), id);
        auto paths = mode == source::direct ? select(selector) : str{};
        ack.string(str(read_only ? "r0" : "w0") +
                   export_host::host_name() + paths);
        snappy = features & 2;
        leases = (features & 4) && !read_only;
        ack.number(leases ? 2 : ((features & 1) && read_only && enable_watches()));
        return ack;
    }

    task<void> serve(source mode, bool managed) {
        if (managed) {
            co_await register_mount(link);
            launch()(supervise());
        }
        bool ready = false;
        str packet;
        u32 size;
        while (co_await link.read(reinterpret_cast<char *>(&size), 4)) {
            size = byte_order<std::endian::big>(size);
            if (size < 5 || size > max_packet)
                throw failure{rpc::code::malformed};
            packet.resize(size);
            if (!co_await link.read(packet.data(), size))
                throw failure{rpc::code::malformed};
            input in{packet};
            auto op = in.number<u8>();
            auto id = in.number();
            if (!ready) {
                auto ack = hello(in, op, id, mode);
                co_await link.write(ack.frame());
                if (watches) launch()(notify());
                ready = true;
                continue;
            }
            if (!id) throw failure{rpc::code::malformed};
            SSHO_PROBE(begin, exporter, op, id, size + 4);
            // READ = handle, offset, length. Serve single-page reads inline
            // and only queue fixed-size requests for parallel bulk I/O.
            if (op == u8(rpc::op::read) && in.data.size() == 20 &&
                load_uint<u32>(in.data.data() + 16) > 4096) {
                if (active == slots) co_await drain(slots - 1);
                submit(in.data, id);
                continue;
            }
            // Lookups and small positional reads may pass bulk reads. Changes
            // to handles and file contents wait for every earlier reader.
            const auto code = rpc::op(op);
            if (code != rpc::op::read && code != rpc::op::lookup && active)
                co_await drain();
            [[maybe_unused]] usize sent{};
            for (;;) {
                auto out = dispatch(in, code, id);
                co_await link.write(out.frame());
                sent += out.data.size();
                if (out.type() != u8(rpc::result::page)) break;
            }
            listing.reset();
            SSHO_PROBE(end, exporter, op, id, sent);
        }
        if (active) co_await drain();
    }

    task<void> supervise() {
        export_link control(link.context, true);
        char byte;
        co_await control.read(&byte, 1);
    }

    int run(source mode = source::local, bool managed = false) {
        launch()(serve(mode, managed));
        link.context.run();
        if (failure_reason) std::rethrow_exception(failure_reason);
        return link.finish();
    }
};

task<void> register_mount(export_link &peer) {
    // The credential reader may already have buffered the registration on cin.
    // Only hand stdin to the asynchronous stop monitor after consuming it.
    str request(sizeof(u32), 0);
    if (!std::cin.read(request.data(), sizeof(u32)))
        throw std::runtime_error("Missing mount registration");
    const auto size = load_uint<u32>(request.data());
    if (!size || size > 8192) throw std::runtime_error("Invalid mount registration length");
    request.resize(sizeof(u32) + size);
    if (!std::cin.read(request.data() + sizeof(u32), size))
        throw std::runtime_error("Incomplete mount registration");

    arr<char, 5> greeting;
    if (!co_await peer.read(greeting.data(), greeting.size()) || greeting[0] != 1)
        throw std::runtime_error("Missing dial greeting");
    const auto length = load_uint<u32>(greeting.data() + 1);
    if (!length || length > 69632) throw std::runtime_error("Invalid dial greeting length");
    str body(length, 0);
    if (!co_await peer.read(body.data(), length)) throw std::runtime_error("Incomplete dial greeting");
    co_await peer.write(request);
}
} // namespace

int ssho::export_host::run(int argc, const char *const *argv) try {
    cxxopts::Options options("ssho-export", "Export a directory over SSH or stdio");
    options.add_options()("h,help", "Show help")
        ("root", "Local export directory", cxxopts::value<str>())
        ("read-only", "Disable writes and deletion")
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
    constexpr str_view stream_options[] = {"root", "read-only", "exclude-mount-tree", "cwd"};
    for (const auto &arg : args.arguments()) {
        if (args.count(arg.key()) > 1 && arg.key() != "host-key-sha256")
            throw std::invalid_argument("Duplicate --" + arg.key());
        if (!reverse && !std::ranges::contains(stream_options, arg.key()))
            throw std::invalid_argument("Unexpected stream option --" + arg.key());
    }
    worker_profile summary("ssho-export");
    bool read_only = args["read-only"].as<bool>();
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
    if (argc == 1) {
        csio::io_context context{1};
        export_link stream(context);
        session server{{}, true, {}, false, stream};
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
        csio::io_context context{1};
        export_link stream(context);
        session server{std::move(root), read_only, std::move(cwd), exclude_tree, stream};
        return server.run();
    }
    ssh_options client;
    parse_ssh(client, args);
    client.reconnect = false;
    initialize_network();
    const bool managed = args["managed"].as<bool>();
    return with_ssh(client, managed ? "ssho dial --stdio" : "ssho-mount", [&](auto &context, auto &channel, bool &) {
        export_link peer(context, channel);
        session server{std::move(root), read_only, std::move(cwd), exclude_tree, peer};
        return server.run(session::source::reverse, managed);
    });
} catch (failure) {
    std::cerr << "Malformed RPC request\n";
    return 1;
} catch (const std::exception &e) {
    std::cerr << e.what() << '\n';
    return 1;
}
