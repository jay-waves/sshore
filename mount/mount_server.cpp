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
#include <type_traits>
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
        if (!channel || announced || !valid_mount_root(point))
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
        auto [error, lock] = co_await writer.scoped_lock();
        if (error) throw std::system_error(error);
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

[[noreturn]] void malformed(const char *) { throw failure{code::malformed}; }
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
        throw failure{code::malformed};
    require(!(flags & ~sfs::snapshot_fields), code::unsupported);
    require(change.size <= INT64_MAX, code::failure);
}

attribute_update attributes_of(const msg::setattr &r) {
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
    void attributes(const fio::metadata &st) {
        add(sfs::snapshot_fields);
        add(st);
    }
    explicit reply(const lookup_result &result)
        : reply(result.name ? sfs::result::name : sfs::result::attrs) {
        if (result.name) add(*result.name);
        if (result.attributes) attributes(*result.attributes);
    }
    explicit reply(const fio::metadata &info) : reply(sfs::result::extended) { attributes(info); }
    explicit reply(const str &path) : reply(sfs::result::extended) { add(path); }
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

reply status(u32 value = code::ok) {
    reply out(sfs::result::status);
    out.add(value);
    return out;
}

constexpr u32 max_handles = 1024;
struct directory {
    fio::dir handle;
    directory_cursor cursor;

    directory(fio::dir h, bool filter)
        : handle(std::move(h)), cursor(handle, filter) {}

    reply page() {
        reply out(sfs::result::page);
        out.add(u32{});
        u32 count{};
        while (out.data.size() < transfer_block) {
            auto entry = cursor.next();
            if (!entry) {
                out.data[sfs::prefix_size] = char(sfs::result::last);
                break;
            }
            out.add(entry->name);
            out.attributes({entry->size, entry->mode, entry->atime, entry->mtime});
            ++count;
        }
        store_uint(out.data.data() + reply::body, count);
        return out;
    }
};

task<void> register_mount(export_link &);

struct filesystem_service {
    bool read_only{true};
    fs::path cwd;
    bool exclude_tree{};
    bool leases{};
    u64 revision{1};

    // File identity spans independent exporters. A contending writer signals
    // the owner, then withholds completion until any earlier grant has expired.
    struct mutation_guard {
        const fio::read_claim &claim;
        mutation_guard(filesystem_service &server, const fio::read_claim &c) : claim(c) { ++server.revision; }
        ~mutation_guard() {
            if (!claim.owned()) std::this_thread::sleep_for(read_lease);
        }
    };
    box<export_fs::directory_watches> watches;

    std::map<str, selected_root> scopes;

    filesystem_service() = default;

    filesystem_service(fio::dir root, bool ro, fs::path initial, bool exclude)
        : read_only(ro), cwd(std::move(initial)), exclude_tree(exclude) {
        scopes.emplace(str{}, selected_root{std::move(root), nullptr, "/"});
    }

    // Only local and reverse exports bind a single directory at /.
    bool fixed() const { return scopes.begin()->first.empty(); }

    void grant(str key, selected_root root) {
        auto &name = root.name;
        if (str_view(root.platform) == "windows" && name.size() >= 3 && name[2] == ':') {
            name[1] = char(name[1] | 32);
            name.erase(2, 1);
        }
        scopes.emplace(std::move(key), std::move(root));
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
        require(valid_export_path(name), code::denied);
        if (auto root = scope_for(name); root && (name != "/" || root->drives.empty())) return {};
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
        require(!names.empty(), code::missing);
        return names;
    }

    str select(str_view request) {
        if (!request.starts_with("S") || request.size() <= 10)
            throw std::invalid_argument("Expected a mount grant");
        str key(request.substr(1, 8));
        request.remove_prefix(9);
        if ((request.front() != 'r' && request.front() != 'w') ||
            !valid_mount_root(request.substr(1)))
            throw std::invalid_argument("Invalid mount root");
        read_only = request.front() == 'r';
        auto home = export_host::login_home();
        auto selected = select_root(request.substr(1), home);
        auto login = wire_path(home);
        if (!valid_resolved_root(login) || !valid_resolved_root(selected.name))
            throw std::runtime_error("Invalid export directory");
        auto description = std::format("\n{}\n{}\n{}", selected.platform, login, selected.name);
        grant(std::move(key), std::move(selected));
        return description;
    }

    struct location {
        const fio::dir &root;
        fs::path path;
        const selected_root *scope;
    };

    location resolve_path(str_view name) {
        require(fixed() || valid_export_path(name), code::denied);
        auto root = scope_for(name);
        require(root, code::missing);
        if (!root->drives.empty()) {
            require(name.size() >= 2 && (name.size() == 2 || name[2] == '/'), code::missing);
            auto it = root->drives.find(name[1]);
            require(it != root->drives.end(), code::missing);
            if (!it->second) it->second.emplace(fio::dir::open(str{it->first, ':', '/'}));
            return {*it->second, relative_path(name.substr(2)), root};
        }
        auto path = relative_path(root->name == "/" ? name : name.substr(root->name.size()));
        if (!cwd.empty() && !name.starts_with('/'))
            path = path == "." ? cwd : cwd / path;
        if (exclude_tree) {
            const auto first = *path.begin();
            require(!management_name(first) && !management_alias(first), code::denied);
        }
        return {root->handle, std::move(path), root};
    }

    struct entry {
        file f;
        u32 permissions;
        std::shared_ptr<fio::read_claim> claim;
        alignas(std::atomic_ref<u64>::required_alignment) u64 extent_hint{};
        const selected_root *scope{};
    };
    // Only the stream owner inserts or removes handles, between read groups.
    hash_map<u64, entry> files;
    u64 next = 0;

    // Multiple opens and hard links in this session share a single claim.
    // No registry outlives the last handle. Only the stream owner opens files.
    std::shared_ptr<fio::read_claim> claim_for(const file &f) {
        if (read_only) return {};
        auto key = f.identity();
        for (const auto &[id, item] : files)
            if (item.claim->key == key && item.claim->owned()) return item.claim;
        return std::make_shared<fio::read_claim>(key, f.writable());
    }

    entry &file_for(u64 key, u32 permission = 0) {
        auto it = files.find(key);
        require(it != files.end(), code::failure);
        require(!permission || (it->second.permissions & permission), code::denied);
        return it->second;
    }

    location bind_path(msg::mkdir r) { return writable_path(r.path); }
    location bind_path(msg::remove r) {
        require(r.directory <= 1);
        return writable_path(r.path);
    }
    location bind_path(msg::space r) {
        if (r.path != "/") return resolve_path(r.path);
        auto &scope = scopes.begin()->second;
        return {scope.handle, ".", &scope};
    }
    location bind_path(msg::watch r) {
        require(valid_export_path(r.path) && (r.remove.empty() || valid_export_path(r.remove)));
        return resolve_path(r.path);
    }
    location bind_path(msg::open r) {
        if (r.flags & sfs::prefetch)
            require((read_only || leases) && r.flags == (sfs::read | sfs::prefetch));
        return resolve_path(r.path);
    }
    location bind_path(msg::match r) { return resolve_path(r.path); }

    template<class M> void authorize(const M &request) {
        // OPEN may piggyback a close even when the new open is denied.
        if constexpr (std::same_as<M, msg::open>) {
            if (request.release) require(read_only && files.erase(request.release), code::failure);
        }
        require(!read_only || !request.needs_write(), code::denied);
    }

    reply open(msg::open request, const location &loc) {
        const bool prefetch = request.flags & sfs::prefetch;
        const auto flags = request.flags & ~sfs::prefetch;
        const auto create = creation_mode(flags);
        require(files.size() < max_handles, code::failure);
        auto access = flags & sfs::append ? fio::access::append :
                      flags & sfs::write ? fio::access::write : fio::access::read;
        auto f = fio::open_file(loc.root, loc.path, access, create, (request.mode & 0200) != 0);
        auto claim = claim_for(f);
        if (flags & sfs::truncate) {
            mutation_guard guard(*this, *claim);
            f.resize(0);
        }
        const auto key = ++next;
        reply out(sfs::result::extended);
        out.add(key);
        const auto st = f.stat();
        out.attributes(st);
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
        const auto permissions = flags & (sfs::read | sfs::write);
        files.emplace(key, entry{std::move(f), permissions, std::move(claim), extent, loc.scope});
        return out;
    }

    arr<u64, 11> space(msg::space, const location &loc) {
        auto target = fio::open_file(loc.root, loc.path, fio::access::inspect);
        return volume_info(target, read_only);
    }

    lookup_result lookup(msg::lookup request) {
        const auto op = sfs::lookup(request.mode);
        const auto wire = request.path;
        if (op == sfs::lookup::target) {
            require(supports_readlink(), code::unsupported);
            auto loc = resolve_path(wire);
            auto target = read_link(loc.root, loc.path);
            require(target.has_value(), code::unsupported);
            return {std::move(target), {}};
        }
        const bool resolve = op == sfs::lookup::canonical;
        if (children(wire))
            return {resolve ? opt<str>(wire) : std::nullopt, fio::metadata{0, 0040555, 0, 0}};

        auto loc = resolve_path(wire);
        auto mode = op == sfs::lookup::link ? fio::access::inspect_link : fio::access::inspect;
        auto target = fio::open_file(loc.root, loc.path, mode);
        if (!resolve) return {{}, target.stat()};
        if (!fixed()) return {str(wire), target.stat()};
        return {mount_relative_name(loc.path), target.stat()};
    }

    // Resolve once. Even if a concurrent rename replaces the path, every
    // mutation and the returned snapshot refer to the same opened object.
    fio::metadata setattr(const msg::setattr &request) {
        const auto change = attributes_of(request);
        auto apply = [&](const file &f, const auto &claim) {
            opt<mutation_guard> guard;
            if (change.size) guard.emplace(*this, *claim);
            f.setattr(change);
            return f.stat();
        };
        if (request.options & update::handle) {
            auto &item = file_for(request.handle, change.size ? sfs::write : 0);
            return apply(item.f, item.claim);
        }
        auto loc = writable_path(request.path);
        auto mode = change.size ? fio::access::resize : fio::access::attributes;
        auto f = fio::open_file(loc.root, loc.path, mode);
        return apply(f, change.size ? claim_for(f) : nullptr);
    }

    location writable_path(str_view name) {
        auto loc = resolve_path(name);
        require(loc.path.has_filename() && loc.path.filename() != ".", code::denied);
        loc.path.make_preferred();
        return loc;
    }

    void mkdir(msg::mkdir, const location &loc) { export_fs::mkdir(loc.root, loc.path); }

    void remove(msg::remove request, const location &loc) {
        export_fs::remove(loc.root, loc.path, request.directory);
    }

    void rename(msg::rename request, const location &from, const location &to) {
        require(&from.root == &to.root, code::denied);
        export_fs::rename(from.root, from.path, to.path, request.replace);
    }

    void close(msg::close request) {
        auto node = files.extract(request.handle);
        require(!node.empty(), code::failure);
        node.mapped().f.close();
    }

    lookup_result fstat(msg::fstat request) {
        auto &item = file_for(request.handle);
        auto info = item.f.stat();
        std::atomic_ref(item.extent_hint).store(info.size, std::memory_order_relaxed);
        return {{}, info};
    }

    reply read(msg::read request, str storage) {
        auto [handle, offset, length] = request;
        auto &item = file_for(handle, sfs::read);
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
        auto &item = file_for(request.handle, sfs::write);
        mutation_guard guard(*this, *item.claim);
        item.f.write(request.offset, request.data.bytes);
    }

    str scope(msg::scope request) {
        auto [token, path] = request;
        str key(token);
        require(!fixed() && key.size() == 8, code::denied);
        if (path.empty()) {
            auto it = scopes.find(key);
            require(it != scopes.end() && scopes.size() > 1, code::denied);
            std::erase_if(files, [&](const auto &item) { return item.second.scope == &it->second; });
            scopes.erase(it);
            return {};
        }
        require(valid_mount_root(path) && !scopes.contains(key) && scopes.size() < 256, code::denied);
        try {
            auto selected = select_root(path, export_host::login_home());
            require(valid_resolved_root(selected.name), code::denied);
            auto resolved = selected.name;
            grant(std::move(key), std::move(selected));
            return resolved;
        } catch (const std::invalid_argument &) {
            throw failure{code::denied};
        }
    }

    void watch(msg::watch request, const location &loc) {
        watches->replace(fio::open_dir(loc.root, loc.path), str(request.path), request.remove);
    }

    bool match(msg::match request, const location &loc) {
        require(request.digest.size() == 32);
        return export_fs::match_sha256(loc.root, loc.path, request.digest);
    }

    void sync(msg::sync request) { file_for(request.handle, sfs::write).f.sync(); }

    opt<directory> listing;

    reply list(msg::list request) {
        const auto name = request.path;
        if (auto entries = children(name)) {
            reply out(sfs::result::last);
            out.add(u32(entries->size()));
            for (const auto &child : *entries) {
                out.add(child);
                out.attributes({0, 0040555, 0, 0});
            }
            return out;
        }
        auto loc = resolve_path(name);
        listing.emplace(fio::open_dir(loc.root, loc.path), exclude_tree && loc.path == ".");
        return listing->page();
    }
};

// Only the server sees packet cursors, request IDs and the executor. A handler
// returns void for OK, a value for an extended result, or a custom frame.
struct rpc_server {
    enum class source { local, direct, reverse };
    export_link &link;
    filesystem_service &service;
    bool snappy{};
    str decoded_write;

    rpc_server(export_link &link, filesystem_service &service) : link(link), service(service) {}

    static reply respond(auto operation) try {
        return operation();
    } catch (failure e) {
        return status(e.code);
    } catch (const std::system_error &e) {
        auto ec = e.code();
        return status(ec == std::errc::no_such_file_or_directory ? code::missing :
                      ec == std::errc::file_exists ? code::exists :
                      ec == std::errc::permission_denied ? code::denied : code::failure);
    }

    reply read_reply(msg::read request, str storage = {}) {
        return respond([&] {
            auto out = service.read(request, std::move(storage));
            if (snappy && out.type() == u8(sfs::result::data)) out.compress();
            return out;
        });
    }

    void unpack(sfs::block &block) {
        if (!block.compressed) {
            require(block.bytes.size() <= transfer_block);
            return;
        }
        require(snappy);
        if (decoded_write.empty()) decoded_write.resize(transfer_block);
        auto size = decompress_payload(block.bytes, decoded_write);
        require(size != 0);
        block = {str_view(decoded_write).substr(0, size), false};
    }

    template<class M, auto F> reply invoke(input in) {
        auto request = in.read<M>();
        if constexpr (std::same_as<M, msg::setattr>) validate(request);
        in.finish();
        service.authorize(request);
        if constexpr (std::same_as<M, msg::write>) unpack(request.data);
        auto run = [&](const auto &...paths) -> reply {
            if constexpr (std::is_void_v<decltype((service.*F)(request, paths...))>) {
                (service.*F)(request, paths...);
                return status();
            } else {
                return reply((service.*F)(request, paths...));
            }
        };
        // Virtual directories and handle operations resolve paths only when needed.
        if constexpr (std::is_invocable_v<decltype(F), filesystem_service &, M>) {
            return run();
        } else if constexpr (std::same_as<M, msg::rename>) {
            require(request.replace <= 1);
            auto from = service.writable_path(request.from);
            return run(from, service.writable_path(request.to));
        } else {
            return run(service.bind_path(request));
        }
    }

    reply dispatch(sfs::op op, input in) {
        static constexpr auto table = [] consteval {
            arr<reply (rpc_server::*)(input), 256> handlers{};
            sfs::bind_methods<filesystem_service>([&]<class M, auto F> {
                handlers[u8(M::opcode)] = &rpc_server::invoke<M, F>;
            });
            return handlers;
        }();

        // Only OPEN and LOOKUP multiplex two request layouts on one opcode.
        if (op == sfs::op::lookup) {
            auto mode = sfs::lookup(in.peek<u8>());
            require(mode <= sfs::lookup::target);
            if (mode == sfs::lookup::handle) return invoke<msg::fstat, &filesystem_service::fstat>(in);
        }
        if (op == sfs::op::open && in.peek<u32>() == sfs::directory)
            return invoke<msg::mkdir, &filesystem_service::mkdir>(in);
        if (op == sfs::op::watch) require(bool(service.watches), code::unsupported);
        if (op == sfs::op::mounted) {
            require(link.announce(in.decode<msg::mounted>().point));
            return reply(sfs::result::extended);
        }
        auto handler = table[u8(op)];
        require(handler != nullptr);
        return (this->*handler)(in);
    }

    std::stop_source stop;
    std::exception_ptr failure_reason;

    task<void> notify() {
        for (;;) {
            auto batch = co_await service.watches->next();
            if (batch.reset) batch.paths = {str{}};
            for (const auto &dir : batch.paths) {
                reply event{sfs::result(directory_change)};
                event.add(dir);
                co_await link.write(event.frame(0));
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

    task<reply> disk_read(msg::read request, str storage) {
        co_return read_reply(request, std::move(storage));
    }

    task<void> bulk(msg::read request, u32 id) {
        str storage;
        if (!buffers.empty()) {
            storage = std::move(buffers.back());
            buffers.pop_back();
        }
        auto out = co_await capy::run(disk->get_executor())(disk_read(request, std::move(storage)));
        // At most one bulk writer can queue at the shared output. A lookup
        // or notification can then pass the rest of a completed read batch.
        auto [ec, lock] = co_await bulk_writer.scoped_lock();
        if (ec) throw std::system_error(ec);
        co_await link.write(out.frame(id));
        SSHO_PROBE(end, exporter, sfs::op::read, id, out.data.size());
        if (out.type() == u8(sfs::result::data)) buffers.push_back(std::move(out.data));
    }

    // A bulk completion frees one slot. Other tasks own the session lifetime.
    void launch(task<void> work, bool is_bulk = false) {
        if (is_bulk) ++active;
        capy::run_async(link.context.get_executor(), stop.get_token(),
            [this, is_bulk](std::exception_ptr error = {}) noexcept {
                if (error && !stop.stop_requested()) failure_reason = error;
                if (!is_bulk || error) stop.request_stop();
                if (is_bulk) {
                    --active;
                    progress.set();
                }
            })(std::move(work));
    }

    task<void> drain(usize limit = 0) {
        while (active > limit) {
            progress.clear();
            auto [ec] = co_await progress.wait();
            if (ec) throw std::system_error(ec);
        }
    }

    bool enable_watches() {
        try {
            service.watches = std::make_unique<export_fs::directory_watches>(link.context);
            return true;
        } catch (const std::system_error &) {
            return false; // Advisory only. Normal TTL caching still works.
        }
    }

    reply hello(input in, u8 op, u32 id, source mode) {
        require(op == u8(sfs::op::hello) && id == sfs::version);
        auto [selector, features] = in.decode<msg::hello>();
        require(features <= 7);
        require(mode == source::direct || selector == "peer" || (mode == source::local && selector.empty()));
        reply ack(sfs::result::ready);
        auto paths = mode == source::direct ? service.select(selector) : str{};
        auto identity = str(service.read_only ? "r0" : "w0") + export_host::host_name() + paths;
        snappy = features & 2;
        service.leases = (features & 4) && !service.read_only;
        auto capabilities = service.leases ? 2u :
            u32((features & 1) && service.read_only && enable_watches());
        ack.add(sfs::ready{identity, capabilities});
        return ack;
    }

    task<void> serve(source mode, bool managed) {
        if (managed) {
            co_await register_mount(link);
            launch(supervise());
        }
        bool ready = false;
        str packet;
        u32 size;
        while (co_await link.read(reinterpret_cast<char *>(&size), 4)) {
            size = byte_order<std::endian::big>(size);
            require(size >= sfs::routing_size && size <= sfs::max_frame);
            packet.resize(size);
            require(co_await link.read(packet.data(), size));
            input in{packet};
            auto op = in.number<u8>();
            auto id = in.number();
            if (!ready) {
                auto ack = hello(in, op, id, mode);
                co_await link.write(ack.frame(id));
                if (service.watches) launch(notify());
                ready = true;
                continue;
            }
            require(id != 0);
            SSHO_PROBE(begin, exporter, op, id, size + 4);
            const auto code = sfs::op(op);
            // Bulk reads own their arguments. No packet views escape to the disk pool.
            opt<msg::read> request;
            if (code == sfs::op::read && in.body.size() == sfs::wire_size(msg::read{})) {
                request = in.decode<msg::read>();
                if (request->length > 4096) {
                    if (active == slots) co_await drain(slots - 1);
                    if (!disk) disk.emplace(std::clamp<unsigned>(std::thread::hardware_concurrency(), 2, slots));
                    launch(bulk(*request, id), true);
                    continue;
                }
            }
            // Mutations wait for every earlier reader.
            if (code != sfs::op::read && code != sfs::op::lookup && active)
                co_await drain();
            auto out = request ? read_reply(*request) : respond([&] { return dispatch(code, in); });
            [[maybe_unused]] usize sent{};
            for (;;) {
                co_await link.write(out.frame(id));
                sent += out.data.size();
                if (out.type() != u8(sfs::result::page)) break;
                out = respond([&] { return service.listing->page(); });
            }
            service.listing.reset();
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
        launch(serve(mode, managed));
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
            cwd = relative_path(args["cwd"].as<str>());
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
        filesystem_service service;
        return rpc_server(stream, service).run(rpc_server::source::direct);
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
        filesystem_service service{std::move(root), read_only, std::move(cwd), exclude_tree};
        return rpc_server(stream, service).run();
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
        filesystem_service service{std::move(root), read_only, std::move(cwd), exclude_tree};
        return rpc_server(peer, service).run(rpc_server::source::reverse, managed);
    });
} catch (failure) {
    std::cerr << "Malformed RPC request\n";
    return 1;
} catch (const std::exception &e) {
    std::cerr << e.what() << '\n';
    return 1;
}
