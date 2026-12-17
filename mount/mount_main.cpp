#include "ssh_client.hpp"
#include "mount_sftp.hpp"

namespace {
int run(int argc, char **argv) {
    cxxopts::Options options("ssho-mount", "SFTP mount");
    options.add_options()("h,help", "Show help")
        ("mount-point", "Local mount point", cxxopts::value<std::string>())
        ("remote-root", "SFTP directory (relative paths and ~ start at login home)", cxxopts::value<std::string>());
    options.add_options()("read-only", "Disable remote changes (default allows writes and deletion)");
#ifdef _WIN32
    options.add_options()("mirror", "Expose the remote subtree under its full path")
                         ("windows-paths", "Map Windows drive letters and match mirror names without case");
#endif
    options.add_options()("stats", "Write mount counters to stderr at shutdown");
    add_ssh_options(options);
    auto args = options.parse(argc, argv);
    if (args.count("help")) {
        std::cout << options.help() << '\n';
        return 0;
    }
    if (!args.unmatched().empty())
        throw std::invalid_argument("Unexpected argument");
    for (const auto &arg : args.arguments()) {
        if (args.count(arg.key()) > 1 && arg.key() != "known-hosts" && arg.key() != "identity-file")
            throw std::invalid_argument("Duplicate --" + arg.key());
    }
    auto required = [&](const std::string &name) {
        if (!args.count(name) || args[name].as<std::string>().empty())
            throw std::invalid_argument("Missing --" + name);
        return args[name].as<std::string>();
    };
    auto port = [&](const std::string &name, bool allow_zero = false) {
        uint16_t number;
        const auto text = required(name);
        if (allow_zero && text == "0")
            return uint16_t{0};
        if (!parse_port(text, &number))
            throw std::invalid_argument("Invalid --" + name);
        return number;
    };
    ssh_options client;
    parse_ssh(client, args, required, port);
    auto point = required("mount-point");
    const bool writable = !args["read-only"].as<bool>();
    auto root = required("remote-root");
    if (point.front() == '-')
        throw std::invalid_argument("Invalid mount point");
#ifdef _WIN32
    if (args["windows-paths"].as<bool>()) {
        std::replace(root.begin(), root.end(), '\\', '/');
        if (root.size() >= 2 && ssho::volume_mirror::letter(root[0]) && root[1] == ':') {
            if (root.size() < 3 || root[2] != '/')
                throw std::invalid_argument("Expected an absolute drive path");
            root.insert(0, "/");
        }
    }
#endif
    winsock network;
#ifdef _WIN32
    if (!network.ok)
        throw std::runtime_error("winsock initialization failed");
#endif
    return with_ssh(client, [&](auto &context, auto &socket, ssh_session session) {
        ssho::sftp_mount remote(context, socket, session, root, writable);
#ifdef _WIN32
        remote.mirror = {remote.remote_root(), args["mirror"].as<bool>(), args["windows-paths"].as<bool>()};
#endif
        int rc = ssho::serve_mount(remote, point);
        if (args["stats"].as<bool>()) {
            const auto &m = remote.metrics();
            std::cerr << R"({"type":"mount_stats","stat_hits":)" << m.stat_hits
                      << R"(,"list_hits":)" << m.list_hits << R"(,"read_hits":)" << m.read_hits
                      << R"(,"read_bytes":)" << m.read_bytes << R"(,"write_bytes":)" << m.write_bytes
                      << R"(,"batches":)" << m.batches << "}" << std::endl;
        }
        return rc;
    });
}
} // namespace

int main(int argc, char **argv) {
    spdlog::set_default_logger(spdlog::stderr_color_mt("mount"));
    try {
        return run(argc, argv);
    } catch (const cxxopts::exceptions::exception &error) {
        spdlog::error("{}", error.what());
    } catch (const std::invalid_argument &error) {
        spdlog::error("{}", error.what());
    } catch (const std::exception &error) {
        spdlog::error("{}", error.what());
        return 1;
    }
    return 2;
}
