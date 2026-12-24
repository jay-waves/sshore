#ifdef _WIN32
#include "command.hpp"
#include "windows/wsl.hpp"
#endif
#include <iostream>
#include <system_error>

int run_pty_server(int argc, char **argv);

int main(int argc, char **argv) try {
#ifdef _WIN32
    if (argc >= 3 && ssho::str_view(argv[1]) == "--plain-wsl") {
        ssho::str command;
        if (argc > 3) {
            if (argc < 5 || ssho::str_view(argv[3]) != "--" || !argv[4][0])
                throw std::invalid_argument("use --plain-wsl DISTRO [-- COMMAND [ARG...]]");
            ssho::str words;
            for (int i = 4; i < argc; ++i) pty::append_word(words, argv[i]);
            command = "sh -lc";
            pty::append_word(command, words);
        }
        auto code = ssho::wsl::launch_interactive(argv[2], command);
        if (!code) throw std::system_error(code.error(), "launch WSL console");
        return static_cast<int>(*code);
    }
#endif
    return run_pty_server(argc, argv);
} catch (const std::exception &e) {
    std::cerr << e.what() << '\n';
    return 1;
}
