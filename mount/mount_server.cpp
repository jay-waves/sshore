#include "byte_order.hpp"
#include "export_platform.hpp"
#include "export_request.hpp"
#include "export_watch.hpp"
#include "mount_protocol.hpp"
#include "probes.hpp"
#include "profile.hpp"
#include "sfs.hpp"
#include "sfs_codec.hpp"
#include "snappy_frame.hpp"
#include "ssh_channel_stream.hpp"
#include "ssh_client.hpp"
#include "stdio_stream.hpp"

#include <boost/capy/cond.hpp>
#include <boost/capy/ex/async_event.hpp>
#include <boost/capy/ex/async_mutex.hpp>
#include <boost/capy/ex/run.hpp>
#include <boost/capy/ex/thread_pool.hpp>
#include <boost/capy/io/any_read_stream.hpp>
#include <boost/capy/io/any_write_stream.hpp>
#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>
#include <cxxopts.hpp>

#include <algorithm>
#include <atomic>
#include <bit>
#include <cstring>
#include <filesystem>
#include <format>
#include <iostream>
#include <memory>
#include <set>
#include <stdexcept>
#include <thread>
#include <utility>

#ifdef _WIN32
#include "windows/registration_input.hpp"
#endif

namespace {
using namespace ssho;
using namespace ssho::export_server;
namespace msg = sfs::msg;
using fio::file;

// The session executor owns both directions, including reverse SSH.
class export_link {
    ssh_channel_stream *channel{};
    opt<stdio_stream> pipes;
    capy::any_read_stream input;
    capy::any_write_stream output;
    arr<char, 4096> buffer;
    str_view pending;
    capy::async_mutex writer;
    bool announced{}, write_failed{};

public:
    csio::io_context &context;
    export_link(csio::io_context &ctx, ssh_channel_stream &stream)
        : channel(&stream), input(&stream), output(&stream), context(ctx) {}

    explicit export_link(csio::io_context &ctx, bool input_only = false) : context(ctx) {
        pipes.emplace(ctx, input_only);
        input = capy::any_read_stream(&*pipes);
        if (!input_only) output = capy::any_write_stream(&*pipes);
    }

    bool announce(str_view point) {
        if (!channel || announced || point.empty() || point.size() > max_root ||
            point.contains('\0') || point.find_first_of("\r\n") != point.npos)
            return false;
        std::cout << "ready " << point << std::endl;
        announced = true;
        return true;
    }

    task<bool> read(char *dest, usize size) {
        // A single pipe read often holds the prefix and an entire request batch.
        // Large WRITE bodies go directly into the caller's packet.
        if (pending.empty() && size < buffer.size()) {
            auto [ec, n] = co_await input.read_some(capy::mutable_buffer(buffer.data(), buffer.size()));
            if (ec == capy::cond::eof && !n) co_return false;
            if (ec || !n) throw std::ios_base::failure("Cannot read mount frame");
            pending = {buffer.data(), n};
        }
        const auto copied = pending.copy(dest, size);
        pending.remove_prefix(copied);
        if (copied < size) {
            auto [ec, n] = co_await capy::read(input, capy::mutable_buffer(dest + copied, size - copied));
            if (ec || copied + n != size) throw std::ios_base::failure("Incomplete mount frame");
        }
        co_return true;
    }

    task<void> write(str_view data) {
        auto [error] = co_await writer.lock();
        if (error) throw std::system_error(error);
        capy::async_mutex::lock_guard lock(&writer);
        if (write_failed) throw std::ios_base::failure("Mount output closed");
        // Never append another frame after a partial write, even during cancellation.
        write_failed = true;
        auto [ec, n] = co_await capy::write(output, capy::const_buffer(data.data(), data.size()));
        if (ec || n != data.size()) throw std::ios_base::failure("Cannot write mount frame");
        write_failed = false;
    }

    int finish() {
        return channel ? channel->finish(announced ? 0 : 1) : 0;
    }
};

[[noreturn]] void malformed(const char *) { throw failure{sfs::code::malformed}; }
using input = sfs::reader<malformed>;

void validate(const sfs::msg::setattr &change) {
    const auto options = change.options, flags = change.flags;
    const auto omit = options & (update::omit_access | update::omit_write);
    const auto protection = options & (update::protect | update::unprotect);
    if ((options & ~update::mask) || omit == (update::omit_access | update::omit_write) ||
        (omit && !(flags & sfs::attr_times)) ||
        ((options & update::shrink_only) && (flags != sfs::attr_size || protection)) ||
        protection == (update::protect | update::unprotect) ||
        (protection && (flags & sfs::attr_mode)))
        throw failure{sfs::code::malformed};
    if (flags & ~sfs::snapshot_fields) throw failure{sfs::code::unsupported};
    if (change.size > INT64_MAX) throw failure{sfs::code::failure};
}

struct reply {
    str data;
    // Reserve the frame prefix so a reply takes one stream write under the lock.
    static constexpr usize body = sfs::header_size;
    reply(u8 type, u32 id, str storage = {}) : data(std::move(storage)) {
        sfs::start_frame(data, type, id);
    }
    u8 type() const { return u8(data[sfs::prefix_size]); }
    void set_count(u32 count) { store_uint(data.data() + body, count); }
    void add(const auto &value) { sfs::encode(data, value); }
    void attributes(u64 size, u32 mode, u32 atime, u32 mtime) {
        add(sfs::snapshot_fields);
        add(sfs::metadata{size, mode, atime, mtime});
    }
    u64 attributes(const fio::fd &f) {
        auto st = f.stat();
        attributes(st.size, st.mode, st.atime, st.mtime);
        return st.size;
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

    str_view frame() {
        sfs::finish_frame(data);
        return data;
    }
};

reply status(u32 id, u32 code = sfs::code::ok) {
    reply out(u8(sfs::result::status), id);
    out.add(code);
    return out;
}

constexpr u32 max_handles = 1024;
constexpr u32 max_packet = sfs::max_frame;
struct directory {
    fio::dir handle;
    directory_cursor cursor;

    directory(fio::dir h, bool filter)
        : handle(std::move(h)), cursor(handle, filter) {}

    reply page(u32 id) {
        reply out(u8(sfs::result::page), id);
        constexpr auto limit = transfer_block;
        out.add(u32{});
        u32 count{};
        while (out.data.size() < limit) {
            auto entry = cursor.next();
            if (!entry) {
                out.data[sfs::prefix_size] = char(sfs::result::last);
                break;
            }
            out.add(entry->name);
            out.attributes(entry->size, entry->mode, entry->atime, entry->mtime);
            ++count;
        }
        out.set_count(count);
        return out;
    }
};

task<void> register_mount(export_link &);

struct session {
    bool read_only;
    fs::path cwd;
    bool exclude_tree;
    export_link &link;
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

    std::map<str, selected_root> scopes;

    explicit session(export_link &stream) : read_only(true), exclude_tree(false), link(stream) {}

    session(fio::dir root, bool ro, fs::path initial, bool exclude, export_link &stream)
        : read_only(ro), cwd(std::move(initial)), exclude_tree(exclude), link(stream) {
        scopes.emplace(str{}, selected_root{std::move(root), nullptr, "/"});
    }

    // Only local and reverse exports bind a single directory at /.
    bool fixed() const { return scopes.begin()->first.empty(); }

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
        if (fixed()) return {};
        if (!valid_export_path(name)) throw failure{sfs::code::denied};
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
        if (names.empty()) throw failure{sfs::code::missing};
        return names;
    }

    str select(str_view request) {
        if (!request.starts_with("S") || request.size() <= 10)
            throw std::invalid_argument("Expected a mount grant");
        str key(request.substr(1, 8));
        request.remove_prefix(9);
        if (request.empty() || (request.front() != 'r' && request.front() != 'w') ||
            !valid_mount_root(request.substr(1)))
            throw std::invalid_argument("Invalid mount root");
        read_only = request.front() == 'r';
        auto home = export_host::login_home();
        auto selected = select_root(request.substr(1), home);
        auto login = wire_path(home);
        if (!valid_resolved_root(login) || !valid_resolved_root(selected.name))
            throw std::runtime_error("Invalid export directory");
        auto description = std::format("\n{}\n{}\n{}", selected.platform, login, selected.name);
        selected.name = visible_root(selected);
        scopes.emplace(key, std::move(selected));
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
        if (!fixed() && !valid_export_path(name))
            throw failure{sfs::code::denied};
        auto root = scope_for(name);
        if (!root) throw failure{sfs::code::missing};
        if (!root->drives.empty()) {
            if (name.size() < 2 || (name.size() > 2 && name[2] != '/'))
                throw failure{sfs::code::missing};
            auto it = root->drives.find(name[1]);
            if (it == root->drives.end()) throw failure{sfs::code::missing};
            if (!it->second) it->second.emplace(fio::dir::open(str{it->first, ':', '/'}));
            return {*it->second, relative_path(name.substr(2))};
        }
        auto path = relative_path(root->name == "/" ? name : name.substr(root->name.size()));
        if (!cwd.empty() && !name.starts_with('/'))
            path = path == "." ? cwd : cwd / path;
        if (exclude_tree) {
            const auto first = *path.begin();
            if (management_name(first))
                throw failure{sfs::code::denied};
            // Reject DOS aliases of hidden root entries.
            if (management_alias(first))
                throw failure{sfs::code::denied};
        }
        return {root->handle, std::move(path)};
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
            throw failure{sfs::code::failure};
        return it->second;
    }

    entry &file_for(u64 handle, u32 permission) {
        auto &item = require_handle(handle);
        if (!(item.access & permission))
            throw failure{sfs::code::denied};
        return item;
    }

    void check_capacity() const {
        if (files.size() >= max_handles)
            throw failure{sfs::code::failure};
    }

    reply open(input in, u32 id) {
        if (in.peek<u32>() == sfs::directory)
            return mutate(mutation::mkdir, id, in.decode<msg::mkdir>().path);
        auto [flags, mode, name, release] = in.decode<msg::open>();
        const bool prefetch = flags & sfs::prefetch;
        if (prefetch) {
            if (!(read_only || leases) || flags != (sfs::read | sfs::prefetch))
                throw failure{sfs::code::malformed};
            flags = sfs::read;
        }
        bool writable_on_create = (mode & 0200) != 0;
        if (release && (!read_only || !files.erase(release))) throw failure{sfs::code::failure};
        auto [root, path] = resolve_path(name);
        const bool write = flags & sfs::write;
        if (write && read_only)
            throw failure{sfs::code::denied};
        const auto create = creation_mode(flags);
        check_capacity();
        auto access = write ? fio::access::write : fio::access::read;
        auto f = fio::open_file(root, path, access, create, writable_on_create);
        auto claim = claim_for(f, write);
        if (flags & sfs::truncate) {
            mutation_guard guard(*this, *claim);
            f.resize(0);
        }
        const auto key = ++next;
        reply out(u8(sfs::result::extended), id);
        out.add(key);
        const auto st = f.stat();
        out.attributes(st.size, st.mode, st.atime, st.mtime);
        const auto extent = st.size;
        const bool grant = prefetch && (read_only || claim->available());
        if (leases) out.add(grant ? revision : 0);
        if (grant && extent && extent <= sfs::inline_limit && (st.mode & 0170000) == 0100000) {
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
        auto [name] = in.decode<msg::space>();
        auto [root, path] = name == "/" ? location{scopes.begin()->second.handle, "."} : resolve_path(name);
        auto target = fio::open_file(root, path, fio::access::inspect);
        reply out(u8(sfs::result::extended), id);
        for (auto value : volume_info(target, read_only))
            out.add(value);
        return out;
    }

    reply lookup(str_view wire, u32 id, sfs::lookup op) {
        const bool resolve = op == sfs::lookup::canonical;
        reply out(resolve ? u8(sfs::result::name) : u8(sfs::result::attrs), id);
        if (children(wire)) {
            if (resolve) out.add(wire);
            out.attributes(0, 0040555, 0, 0);
            return out;
        }
        auto [root, path] = resolve_path(wire);
        auto mode = op == sfs::lookup::link ? fio::access::inspect_link : fio::access::inspect;
        auto target = fio::open_file(root, path, mode);
        if (resolve && !fixed()) out.add(wire);
        else if (resolve) {
            str name;
            if (path != ".") {
                auto bytes = path.generic_u8string();
                name += '/';
                name.append(reinterpret_cast<const char *>(bytes.data()), bytes.size());
            }
            out.add(name.empty() ? "/" : name);
        }
        out.attributes(target);
        return out;
    }

    // Resolve once. Even if a concurrent rename replaces the path, every
    // mutation and the returned snapshot refer to the same opened object.
    reply set_attributes(input in, u32 id) {
        if (read_only) throw failure{sfs::code::denied};
        auto change = in.read<msg::setattr>();
        validate(change);
        in.finish();
        const bool resize = change.flags & sfs::attr_size;
        auto apply = [&](file &f, bool writable_handle) {
            if ((change.options & update::shrink_only) && change.size >= f.size())
                change.flags &= ~sfs::attr_size;
            apply_attributes(f, writable_handle, change.flags, change.options,
                             change.mode & 07777, change.atime, change.mtime, change.size);
            reply out(u8(sfs::result::extended), id);
            out.attributes(f);
            return out;
        };
        if (change.options & update::handle) {
            auto &item = require_handle(change.handle);
            const bool writable = item.access & sfs::write;
            if (resize && !writable)
                throw failure{sfs::code::denied};
            if (!resize) return apply(item.f, writable);
            mutation_guard guard(*this, *item.claim);
            return apply(item.f, writable);
        }
        auto [root, path] = resolve_path(change.path);
        if (path.filename().empty() || path.filename() == ".")
            throw failure{sfs::code::denied};
        auto f = fio::open_file(root, path, resize ? fio::access::resize : fio::access::attributes);
        if (!resize) return apply(f, true);
        auto claim = claim_for(f, true);
        mutation_guard guard(*this, *claim);
        return apply(f, true);
    }

    enum class mutation { mkdir, rename, rmdir, remove };
    reply mutate(mutation op, u32 id, str_view name, str_view to = {}, bool replace = false) {
        if (read_only)
            throw failure{sfs::code::denied};
        auto operand = [&](str_view wire) {
            auto [root, path] = resolve_path(wire);
            if (path.filename().empty() || path.filename() == ".")
                throw failure{sfs::code::denied};
            path.make_preferred();
            return location{root, std::move(path)};
        };
        auto [root, path] = operand(name);
        fs::path dest;
        if (op == mutation::rename) {
            auto target = operand(to);
            if (&target.root != &root)
                throw failure{sfs::code::denied};
            dest = std::move(target.path);
        }
        if (op == mutation::rename)
            export_fs::rename(root, path, dest, replace);
        else if (op == mutation::mkdir)
            export_fs::mkdir(root, path);
        else
            export_fs::remove(root, path, op == mutation::rmdir);
        return status(id);
    }

    reply readlink(str_view name, u32 id) {
        if (!supports_readlink())
            throw failure{sfs::code::unsupported};
        auto [root, path] = resolve_path(name);
        auto target = read_link(root, path);
        if (!target)
            throw failure{sfs::code::unsupported};
        reply out(u8(sfs::result::name), id);
        out.add(*target);
        return out;
    }

    reply close(input in, u32 id) {
        auto [key] = in.decode<msg::close>();
        auto node = files.extract(key);
        if (node.empty())
            throw failure{sfs::code::failure};
        node.mapped().f.close();
        return status(id);
    }

    reply fstat(u64 key, u32 id) {
        reply out(u8(sfs::result::attrs), id);
        auto &item = require_handle(key);
        std::atomic_ref(item.extent_hint).store(out.attributes(item.f), std::memory_order_relaxed);
        return out;
    }

    reply read(msg::read request, u32 id, str storage) {
        auto [handle, offset, length] = request;
        auto &item = file_for(handle, sfs::read);
        auto len = std::min(length, transfer_block);
        reply out(u8(sfs::result::data), id, std::move(storage));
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
            return status(id, sfs::code::eof);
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

    reply write(input in, u32 id) {
        auto [handle, offset, payload] = in.decode<msg::write>();
        auto &item = file_for(handle, sfs::write);
        auto [data, compressed] = payload;
        if (compressed) {
            if (!snappy)
                throw failure{sfs::code::malformed};
            if (decoded_write.empty())
                decoded_write.resize(transfer_block);
            const auto size = decompress_payload(data, decoded_write);
            if (!size)
                throw failure{sfs::code::malformed};
            data = str_view(decoded_write).substr(0, size);
        }
        if (data.size() > transfer_block) throw failure{sfs::code::malformed};
        mutation_guard guard(*this, *item.claim);
        item.f.write(offset, data, item.access & sfs::append);
        return status(id);
    }

    reply change_scope(input in, u32 id) {
        auto [token, path] = in.decode<msg::scope>();
        str key(token);
        if (fixed() || key.size() != 8) throw failure{sfs::code::denied};
        reply out(u8(sfs::result::extended), id);
        if (path.empty()) {
            auto it = scopes.find(key);
            if (it == scopes.end() || scopes.size() == 1) throw failure{sfs::code::denied};
            for (auto f = files.begin(); f != files.end();) {
                if (f->second.scope == &it->second) f = files.erase(f);
                else ++f;
            }
            scopes.erase(it);
            out.add(str_view{});
        } else {
            if (!valid_mount_root(path) || scopes.contains(key) || scopes.size() >= 256)
                throw failure{sfs::code::denied};
            try {
                auto selected = select_root(path, export_host::login_home());
                if (!valid_resolved_root(selected.name)) throw failure{sfs::code::denied};
                out.add(selected.name);
                selected.name = visible_root(selected);
                scopes.emplace(key, std::move(selected));
            } catch (const std::invalid_argument &) {
                throw failure{sfs::code::denied};
            }
        }
        return out;
    }

    reply mounted(input in, u32 id) {
        auto [point] = in.decode<msg::mounted>();
        if (!link.announce(point))
            throw failure{sfs::code::malformed};
        return reply(u8(sfs::result::extended), id);
    }

    reply watch(input in, u32 id) {
        auto [name, remove] = in.decode<msg::watch>();
        if (!valid_export_path(name) || (!remove.empty() && !valid_export_path(remove)))
            throw failure{sfs::code::malformed};
        auto [root, path] = resolve_path(name);
        auto dir = fio::open_dir(root, path);
        watches->replace(std::move(dir), str(name), remove);
        return status(id);
    }

    reply match(input in, u32 id) {
        auto [name, digest] = in.decode<msg::match>();
        auto [root, path] = resolve_path(name);
        if (digest.size() != 32)
            throw failure{sfs::code::malformed};
        reply out(u8(sfs::result::extended), id);
        out.data.push_back(export_fs::match_sha256(root, path, digest) ? 1 : 0);
        return out;
    }

    reply sync_file(input in, u32 id) {
        file_for(in.decode<msg::sync>().handle, sfs::write).f.sync();
        return status(id);
    }

    opt<directory> listing;

    reply list(input in, u32 id) {
        if (listing) return listing->page(id);
        auto [name] = in.decode<msg::list>();
        if (auto entries = children(name)) {
            reply out(u8(sfs::result::last), id);
            out.add(u32(entries->size()));
            for (const auto &child : *entries) {
                out.add(child);
                out.attributes(0, 0040555, 0, 0);
            }
            return out;
        }
        auto [root, path] = resolve_path(name);
        listing.emplace(fio::open_dir(root, path), exclude_tree && path == ".");
        return listing->page(id);
    }

    static reply respond(u32 id, auto operation) try {
        return operation();
    } catch (failure e) {
        return status(id, e.code);
    } catch (const std::system_error &e) {
        auto code = e.code();
        return status(id, code == std::errc::no_such_file_or_directory ? sfs::code::missing :
                          code == std::errc::file_exists ? sfs::code::exists :
                          code == std::errc::permission_denied ? sfs::code::denied : sfs::code::failure);
    }

    reply read_reply(msg::read request, u32 id, str storage = {}) {
        return respond(id, [&] {
            auto out = read(request, id, std::move(storage));
            if (snappy && out.type() == u8(sfs::result::data)) out.compress();
            return out;
        });
    }

    reply dispatch(input in, sfs::op op, u32 id) {
        switch (op) {
        case sfs::op::lookup:
            switch (auto mode = sfs::lookup(in.peek<u8>())) {
            case sfs::lookup::path:
            case sfs::lookup::link:
            case sfs::lookup::canonical: return lookup(in.decode<msg::lookup>().path, id, mode);
            case sfs::lookup::handle: return fstat(in.decode<msg::fstat>().handle, id);
            case sfs::lookup::target: return readlink(in.decode<msg::lookup>().path, id);
            }
            break;
        case sfs::op::list: return list(in, id);
        case sfs::op::open: return open(in, id);
        case sfs::op::close: return close(in, id);
        case sfs::op::write: return write(in, id);
        case sfs::op::setattr: return set_attributes(in, id);
        case sfs::op::remove: {
            auto [directory, path] = in.decode<msg::remove>();
            if (directory > 1) throw failure{sfs::code::malformed};
            return mutate(directory ? mutation::rmdir : mutation::remove, id, path);
        }
        case sfs::op::rename: {
            auto [replace, from, to] = in.decode<msg::rename>();
            if (replace > 1) throw failure{sfs::code::malformed};
            return mutate(mutation::rename, id, from, to, replace);
        }
        case sfs::op::scope: return change_scope(in, id);
        case sfs::op::mounted: return mounted(in, id);
        case sfs::op::space: return space(in, id);
        case sfs::op::match: return match(in, id);
        case sfs::op::watch:
            if (!watches) throw failure{sfs::code::unsupported};
            return watch(in, id);
        case sfs::op::sync: return sync_file(in, id);
        default: break;
        }
        throw failure{sfs::code::malformed};
    }

    std::stop_source stop;
    std::exception_ptr failure_reason;

    task<void> notify() {
        for (;;) {
            auto batch = co_await watches->next();
            if (batch.reset) batch.paths = {str{}};
            for (const auto &dir : batch.paths) {
                reply event(directory_change, 0);
                event.add(dir);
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

    task<reply> disk_read(msg::read request, u32 id, str storage) {
        co_return read_reply(request, id, std::move(storage));
    }

    task<void> bulk(msg::read request, u32 id) {
        str storage;
        if (!buffers.empty()) {
            storage = std::move(buffers.back());
            buffers.pop_back();
        }
        auto out = co_await capy::run(disk->get_executor())(disk_read(request, id, std::move(storage)));
        // At most one bulk writer can queue at the shared output. A lookup
        // or notification can then pass the rest of a completed read batch.
        auto [ec] = co_await bulk_writer.lock();
        if (ec) throw std::system_error(ec);
        capy::async_mutex::lock_guard lock(&bulk_writer);
        co_await link.write(out.frame());
        SSHO_PROBE(end, exporter, sfs::op::read, id, out.data.size());
        if (out.type() == u8(sfs::result::data)) buffers.push_back(std::move(out.data));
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

    void submit(msg::read request, u32 id) {
        if (!disk)
            disk.emplace(std::clamp<unsigned>(std::thread::hardware_concurrency(), 2, slots));
        ++active;
        capy::run_async(link.context.get_executor(), stop.get_token(),
            [this](std::exception_ptr error = {}) noexcept {
                if (error) finish(error);
                --active;
                progress.set();
            })(bulk(request, id));
    }

    task<void> drain(usize limit = 0) {
        while (active > limit) {
            progress.clear();
            auto [ec] = co_await progress.wait();
            if (ec) throw std::system_error(ec);
        }
    }

    reply hello(input in, u8 op, u32 id, source mode) {
        if (op != u8(sfs::op::hello) || id != sfs::version) throw failure{sfs::code::malformed};
        auto [selector, features] = in.decode<msg::hello>();
        if (features > 7 || (mode == source::reverse && selector != "peer") ||
            (mode == source::local && !selector.empty() && selector != "peer"))
            throw failure{sfs::code::malformed};
        reply ack(u8(sfs::result::ready), id);
        auto paths = mode == source::direct ? select(selector) : str{};
        auto identity = str(read_only ? "r0" : "w0") + export_host::host_name() + paths;
        snappy = features & 2;
        leases = (features & 4) && !read_only;
        auto capabilities = leases ? 2u : u32((features & 1) && read_only && enable_watches());
        ack.add(sfs::ready{identity, capabilities});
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
            if (size < sfs::routing_size || size > max_packet)
                throw failure{sfs::code::malformed};
            packet.resize(size);
            if (!co_await link.read(packet.data(), size))
                throw failure{sfs::code::malformed};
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
            if (!id) throw failure{sfs::code::malformed};
            SSHO_PROBE(begin, exporter, op, id, size + 4);
            const auto code = sfs::op(op);
            // Bulk reads own their arguments. No packet views escape to the disk pool.
            opt<msg::read> request;
            if (code == sfs::op::read && in.body.size() == sfs::wire_size(msg::read{})) {
                request = in.decode<msg::read>();
                if (request->length > 4096) {
                    if (active == slots) co_await drain(slots - 1);
                    submit(*request, id);
                    continue;
                }
            }
            // Mutations wait for every earlier reader. Invalid READs fall through
            // to the malformed-op response in dispatch.
            if (code != sfs::op::read && code != sfs::op::lookup && active)
                co_await drain();
            [[maybe_unused]] usize sent{};
            for (;;) {
                auto out = request ? read_reply(*request, id)
                                   : respond(id, [&] { return dispatch(in, code, id); });
                co_await link.write(out.frame());
                sent += out.data.size();
                if (out.type() != u8(sfs::result::page)) break;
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
            throw std::invalid_argument(std::format("Duplicate --{}", arg.key()));
        if (!reverse && !std::ranges::contains(stream_options, arg.key()))
            throw std::invalid_argument(std::format("Unexpected stream option --{}", arg.key()));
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
        session server{stream};
        return server.run(session::source::direct);
    }
    auto name = args["root"].as<str>();
    if (name.empty())
        throw std::invalid_argument("Empty export root");
    fs::path path(std::u8string_view(reinterpret_cast<const char8_t *>(name.data()), name.size()));
    auto root = fio::dir::open(path);
    if (!cwd.empty())
        fio::open_dir(root, cwd);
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
#ifdef _WIN32
    opt<windows::registration_input> startup;
    if (managed) startup.emplace();
#endif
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
