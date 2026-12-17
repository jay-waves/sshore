#include "ssh_client.hpp"
#include "mount_sftp.hpp"

namespace {
std::string remote_hostname(ssh_session session) {
    ssho::detail::ssh_ptr<ssh_channel, ssh_channel_free> channel(ssh_channel_new(session));
    if (!channel || ssh_channel_open_session(channel.get()) != SSH_OK ||
        ssh_channel_request_exec(channel.get(), "hostname") != SSH_OK)
        throw std::runtime_error("Cannot query remote hostname");
    ssh_channel_send_eof(channel.get());
    std::string name;
    char buffer[256];
    for (;;) {
        int n = ssh_channel_read(channel.get(), buffer, sizeof buffer, 0);
        if (n < 0 || name.size() + n > sizeof buffer)
            throw std::runtime_error("Invalid remote hostname response");
        if (!n)
            break;
        name.append(buffer, n);
    }
    while (!name.empty() && (name.back() == '\r' || name.back() == '\n'))
        name.pop_back();
    if (name.empty() || name.find_first_not_of("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-") != name.npos)
        throw std::runtime_error("Invalid remote hostname");
    return name;
}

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
    options.add_options()("managed", "Wait for daemon approval before mounting");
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
    const bool managed = args["managed"].as<bool>();
    bool windows = false;
#ifdef _WIN32
    windows = args["windows-paths"].as<bool>();
#endif
    winsock network;
#ifdef _WIN32
    if (!network.ok)
        throw std::runtime_error("winsock initialization failed");
#endif
    return with_ssh(client, [&](auto &context, auto &socket, ssh_session session) {
        const auto hostname = managed ? remote_hostname(session) : std::string{};
        ssho::sftp_mount remote(context, socket, session, root, writable, managed, windows);
#ifdef _WIN32
        remote.mirror = {remote.remote_root(), args["mirror"].as<bool>(), remote.uses_windows_paths()};
#endif
        if (managed) {
            const auto path = remote.remote_root();
            const auto &home = remote.remote_home();
            for (const auto &value : {std::string_view(path), std::string_view(home)})
                if (!value.starts_with('/') || value.size() > 4096 || value.find_first_of("\r\n") != value.npos)
                    throw std::runtime_error("Invalid remote directory");
            std::cout << "prepare " << hostname << ' ' << socket.remote_endpoint().address().to_string()
                      << ' ' << (remote.uses_windows_paths() ? "windows" : "unix")
                      << '\n' << home << '\n' << path << std::endl;
            std::string action;
            if (!std::getline(std::cin, action) || action != "mount")
                throw std::runtime_error("Mount startup cancelled");
        }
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
