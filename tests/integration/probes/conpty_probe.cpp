#include <Windows.h>
#include <cstdio>
#include <cstdlib>
#include <string>
#include <vector>

#define CHECK(x)                                                                                   \
    do {                                                                                           \
        if (!(x)) {                                                                                \
            fprintf(stderr, "%s failed, error %lu\n", #x, GetLastError());                         \
            std::exit(1);                                                                          \
        }                                                                                          \
    } while (0)

static int client() {
    HANDLE in = GetStdHandle(STD_INPUT_HANDLE), out = GetStdHandle(STD_OUTPUT_HANDLE);
    CHECK(SetConsoleMode(in, ENABLE_PROCESSED_INPUT));
    for (;;) {
        DWORD n;
        INPUT_RECORD record{};
        CHECK(ReadConsoleInputW(in, &record, 1, &n) && n);
        if (record.EventType != KEY_EVENT || !record.Event.KeyEvent.bKeyDown)
            continue;
        wchar_t key = record.Event.KeyEvent.uChar.UnicodeChar;
        if (key == 'q')
            return 0;
        CONSOLE_SCREEN_BUFFER_INFO info{};
        CHECK(GetConsoleScreenBufferInfo(out, &info));
        char line[64];
        int len = sprintf_s(line, "reply-%c-%dx%d!", int(key), info.dwSize.X, info.dwSize.Y);
        CHECK(WriteConsoleA(out, line, len, &n, nullptr));
    }
}

struct pty {
    HPCON token{};
    HANDLE input{}, output{}, child{};
    std::string log;

    void start(COORD size, const wchar_t *shell) {
        HANDLE r, w;
        CHECK(CreatePipe(&r, &input, nullptr, 0) && CreatePipe(&output, &w, nullptr, 0));
        HRESULT hr = CreatePseudoConsole(size, r, w, 0, &token);
        if (FAILED(hr))
            fprintf(stderr, "open %lx\n", hr);
        CHECK(SUCCEEDED(hr));
        CloseHandle(r);
        CloseHandle(w);
        STARTUPINFOEXW si{};
        si.StartupInfo.cb = sizeof(si);
        si.StartupInfo.dwFlags = STARTF_USESTDHANDLES;
        si.StartupInfo.hStdInput = si.StartupInfo.hStdOutput = si.StartupInfo.hStdError =
            INVALID_HANDLE_VALUE;
        SIZE_T bytes = 0;
        InitializeProcThreadAttributeList(nullptr, 1, 0, &bytes);
        std::vector<BYTE> data(bytes);
        si.lpAttributeList = reinterpret_cast<LPPROC_THREAD_ATTRIBUTE_LIST>(data.data());
        CHECK(InitializeProcThreadAttributeList(si.lpAttributeList, 1, 0, &bytes));
        CHECK(UpdateProcThreadAttribute(si.lpAttributeList, 0, PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE,
                                        token, sizeof(token), nullptr, nullptr));
        PROCESS_INFORMATION pi{};
        wchar_t path[MAX_PATH], args[] = L"probe client";
        wchar_t script[] = L"niu --norc -i";
        CHECK(GetModuleFileNameW(nullptr, path, MAX_PATH));
        CHECK(CreateProcessW(shell ? shell : path, shell ? script : args, nullptr, nullptr, FALSE,
                             EXTENDED_STARTUPINFO_PRESENT, nullptr, nullptr, &si.StartupInfo, &pi));
        DeleteProcThreadAttributeList(si.lpAttributeList);
        CloseHandle(pi.hThread);
        child = pi.hProcess;
        CHECK(SUCCEEDED(ReleasePseudoConsole(token)));
        printf("child %lu\n", pi.dwProcessId);
    }

    void send(char key, bool shell) {
        std::string data(1, key);
        if (shell)
            data = key == 'q' ? "exit 0\r" : "echo reply-'" + data + "X'\r";
        DWORD n;
        CHECK(WriteFile(input, data.data(), DWORD(data.size()), &n, nullptr) && n == data.size());
    }

    void expect(const char *text) {
        auto end = GetTickCount64() + 5000;
        while (log.find(text) == std::string::npos && GetTickCount64() < end) {
            DWORD n;
            CHECK(PeekNamedPipe(output, nullptr, 0, nullptr, &n, nullptr));
            if (!n) {
                Sleep(10);
                continue;
            }
            char buf[1024];
            CHECK(ReadFile(output, buf, sizeof(buf), &n, nullptr));
            log.append(buf, n);
        }
        if (log.find(text) == std::string::npos)
            fprintf(stderr, "wanted %s got %s\n", text, log.c_str());
        CHECK(log.find(text) != std::string::npos);
        puts(text);
    }

    void close(bool shell) {
        send('q', shell);
        CHECK(WaitForSingleObject(child, 5000) == WAIT_OBJECT_0);
        DWORD code;
        CHECK(GetExitCodeProcess(child, &code) && code == 0);
        CloseHandle(child);
        // ReleasePseudoConsole must allow EOF before either end is closed.
        char buf[1024];
        DWORD count{};
        while (ReadFile(output, buf, sizeof(buf), &count, nullptr))
            log.append(buf, count);
        CHECK(GetLastError() == ERROR_BROKEN_PIPE);
        ClosePseudoConsole(token);
        CloseHandle(input);
        CloseHandle(output);
    }
};

int wmain(int argc, wchar_t **argv) {
    if (argc == 2 && !wcscmp(argv[1], L"client"))
        return client();
    const wchar_t *shell = argc == 2 ? argv[1] : nullptr;
    setvbuf(stdout, nullptr, _IONBF, 0);
    printf("host %lu\n", GetCurrentProcessId());
    pty a, b;
    a.start({80, 24}, shell);
    b.start({100, 30}, shell);
    if (shell)
        Sleep(500);
    a.send('a', shell);
    b.send('b', shell);
    a.expect(shell ? "reply-aX" : "reply-a-80x24!");
    b.expect(shell ? "reply-bX" : "reply-b-100x30!");
    CHECK(SUCCEEDED(ResizePseudoConsole(a.token, {90, 28})));
    Sleep(200);
    a.send('c', shell);
    a.expect(shell ? "reply-cX" : "reply-c-90x28!");
    a.close(shell);
    b.send('d', shell);
    b.expect(shell ? "reply-dX" : "reply-d-100x30!");
    CHECK(a.log.find("reply-b") == std::string::npos && b.log.find("reply-a") == std::string::npos);
    b.close(shell);
    puts("PASS");
}
