//go:build integration

package tests_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func integrationClient(t *testing.T) string {
	t.Helper()
	binary := os.Getenv("SSHO_TEST_CLIENT")
	if binary == "" {
		binary = os.Getenv("SSHO_TEST_OPENSSH")
	}
	if binary == "" {
		binary = os.Getenv("SSHO_TEST_WINDOWS_CLIENT")
	}
	if binary == "" {
		t.Skip("set SSHO_TEST_OPENSSH or SSHO_TEST_WINDOWS_CLIENT to a built executable")
	}

	return binary
}

// Exercise command parsing and handler validation without creating tasks.
func TestCLI(t *testing.T) {
	binary := integrationClient(t)
	type scenario struct {
		name   string
		args   []string
		status int
		output string
	}
	run := func(tc scenario, audit bool) {
		t.Run(tc.name, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "ssho")
			t.Setenv("SSHO_HOME", state)
			t.Setenv("SSHO_ID", "")
			cmd := exec.CommandContext(t.Context(), binary, tc.args...)
			output, err := cmd.CombinedOutput()
			status := 0
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				status = exit.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			outputMatches := tc.output == "" || strings.Contains(string(output), tc.output)
			if !outputMatches && len(tc.args) > 0 && tc.args[0] == "ls" {
				outputMatches = strings.Contains(string(output), "No WSL distributions, SSH config hosts or connection history.")
			}
			if status != tc.status || !outputMatches {
				t.Fatalf("%v exited %d, expected %d with %q\n%s", tc.args, status, tc.status, tc.output, output)
			}
			if !audit {
				if _, err := os.Stat(state); !os.IsNotExist(err) {
					t.Fatalf("expected account state to remain absent, stat returned %v", err)
				}
				return
			}
			entries, err := os.ReadDir(state)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.Name() != "logs" || !entry.IsDir() {
					t.Errorf("unexpected account state: %s", entry.Name())
				}
			}
		})
	}
	for _, tc := range []scenario{
		{"shell help shows concise WSL example", []string{"shell", "--help"}, 0, "ssho shell Ubuntu22"},
		{"shell tldr shows same WSL example", []string{"shell", "--tldr"}, 0, "ssho shell Ubuntu22"},
		{"copy-id help explains Windows administrator option", []string{"copy-id", "--help"}, 0, "--windows-admins"},
		{"mount rejects the old reverse flag", []string{"mount", "work", "-R"}, 2, ""},
		{"mount rejects removed names", []string{"mount", "work:~", "--name", "home"}, 2, "unsupported option: --name"},
		{"tunnel rejects removed names", []string{"tunnel", "work:udp", "--name", "games"}, 2, "unsupported option: --name"},
		{"mounted directory help needs no live mount", []string{"sh", "./not-mounted:", "--help"}, 0, ""},
		{"ls lists known destinations", []string{"ls"}, 0, "DESTINATION"},
		{"unknown command fails before reading state", []string{"unknown-command"}, 2, "unknown command: unknown-command"},
		{"removed SSH delimiter is rejected", []string{"shell", "work", "--ssh", "-F", "none"}, 2, "--ssh has been removed"},
		{"SSH compression is explicitly disabled", []string{"ping", "work", "-C"}, 2, "SSH option -C is disabled"},
		{"SSH agent forwarding is explicitly disabled", []string{"ping", "work", "-A"}, 2, "SSH option -A is disabled"},
		{"OpenSSH forwarding directs users to ssho tunnel", []string{"ping", "work", "-L", "8080:host:80"}, 2, "SSH option -L is disabled: OpenSSH port forwarding; use ssho tunnel"},
		{"OpenSSH reverse forwarding directs users to ssho tunnel", []string{"shell", "work", "-R", "8080:localhost:80"}, 2, "SSH option -R is disabled: OpenSSH port forwarding; use ssho tunnel local HOST"},
		{"unsupported SSH options are rejected", []string{"ping", "work", "-z"}, 2, "unsupported option: -z"},
		{"SSH port conflicts with -o Port", []string{"a", "work", "-p", "2222", "-o", "Port=22"}, 2, "cannot be combined"},
		{"attached port value is validated", []string{"sh", "work", "-p65536"}, 2, "requires a port from 1 to 65535"},
		{"jump requires a value before the next option", []string{"sh", "work", "-J", "-p", "2222"}, 2, "missing value for -J"},
		{"empty local startup path selects the local account", []string{"sh", ":", "-F", "none"}, 2, "local tasks do not accept SSH options"},
		{"SSH config cannot be repeated", []string{"sh", "work", "-F", "none", "-F", "other"}, 2, "-F may only be specified once"},
		{"local scope rejects SSH options", []string{"attach", "-p2222"}, 2, "local tasks do not accept SSH options"},
		{"cannot attach a typed selector", []string{"attach", "mount/485bad"}, 2, "attach expects a task ID or host"},
		{"cannot attach a scoped selector", []string{"attach", "work:485bad"}, 2, "invalid host"},
		{"kill batch validates every selector before reading task state", []string{"kill", "aabbcc", "known-name"}, 2, "kill requires"},
		{"attach rejects names as flags", []string{"attach", "--name", "dev"}, 2, "unsupported option: --name"},
		{"kill rejects names as flags", []string{"kill", "--name", "dev"}, 2, "unsupported option: --name"},
		{"shell rejects names", []string{"shell", "work", "--name", "db"}, 2, "unsupported option: --name"},
		{"a startup directory must be a path", []string{"shell", "work:editor"}, 2, "invalid startup path"},
		{"shell rejects conflicting PTY modes", []string{"sh", "work", "-tt", "-T", "--", "uptime"}, 2, "mutually exclusive"},
		{"breakaway requires a command", []string{"sh", "--breakaway"}, 2, "requires a local command"},
		{"breakaway rejects a managed PTY", []string{"sh", "--breakaway", "-tt", "--", "uptime"}, 2, "without a PTY"},
		{"breakaway rejects a remote host", []string{"sh", "work", "--breakaway", "--", "uptime"}, 2, "requires a local command"},
		{"no-PTY mode rejects terminal escapes", []string{"sh", "-T", "--no-escape"}, 2, "require a PTY"},
		{"shutdown accepts one account", []string{"kill", "--all", "one", "two"}, 2, "unexpected argument: two"},
		{"empty host cannot become a local shutdown", []string{"kill", "--all", "--", ""}, 2, "empty argument"},
		{"reset requires daemon shutdown scope", []string{"kill", "work", "--reset"}, 2, "--reset requires --all"},
		{"port list takes a single host", []string{"lsof", "work:", ":"}, 2, "unexpected argument"},
		{"port list rejects the attached client endpoint", []string{"lsof", "::"}, 2, "SSH host"},
		{"port list works with redirected output", []string{"lsof"}, 0, "PROCESS"},
		{"DNS tunnel exposes both transports", []string{"tunnel", "--help"}, 0, "work:192.168.1.10:dns"},
		{"QUIC profile needs a reverse target", []string{"tunnel", "local:192.168.1.10:quic"}, 2, "explicit remote host"},
		{"tunnel help shows WSL loopback mapping", []string{"tunnel", "--help"}, 0, "ssho tunnel Fedora7104:127.0.0.2:udp"},
		{"tunnel help shows reverse UDP syntax", []string{"tunnel", "--help"}, 0, "ssho tunnel local:udp work"},
		{"tunnel accepts native IPv4 family flag", []string{"tunnel", "work", "-4", "-4"}, 2, "may only be specified once"},
		{"tunnel accepts native IPv6 family flag", []string{"tunnel", "work", "-6", "-6"}, 2, "may only be specified once"},
		{"tunnel address family options are exclusive", []string{"tunnel", "work", "-4", "-6"}, 2, "mutually exclusive"},
		{"tunnel rejects the old reverse flag", []string{"tunnel", "work", "-R"}, 2, "ssho tunnel local HOST"},
		{"tunnel accepts at most two endpoints", []string{"tun", "local", "work", "other"}, 2, "unexpected argument"},
		{"stats help describes local, SSH and WSL targets", []string{"stats", "--help"}, 0, "WSL distribution"},
		{"stats shows local host summary", []string{"stats"}, 0, "amd64"},
		{"native verbose flag emits debug diagnostics", []string{"stats", "-v"}, 0, "[DEBUG] collecting local host statistics"},
		{"long verbose flag emits the same debug diagnostics", []string{"stats", "--verbose"}, 0, "[DEBUG] collecting local host statistics"},
		{"verbose flag works before the command", []string{"--verbose", "stats"}, 0, "[DEBUG] collecting local host statistics"},
		{"verbose aliases share duplicate detection", []string{"stats", "-v", "--verbose"}, 2, "may only be specified once"},
		{"startup reserves IPv6-shaped origin", []string{"sh", "::1"}, 2, "select : or an SSH host"},
	} {
		run(tc, false)
	}
	// These commands reach the handler, which can record the failure in the client log.
	for _, tc := range []scenario{
		{"remote startup directory may end in a literal colon", []string{"sh", "work:/srv/build:"}, 1, "an interactive terminal is required"},
		{"virtual destinations cannot recurse", []string{"tunnel", "work:127.9.0.12:udp"}, 2, "IPv4"},
		{"subnets cannot become tunnel targets", []string{"tunnel", "work:192.168.1.0/24"}, 2, "IPv4"},
		{"tunnels reject a wildcard address", []string{"tunnel", "local:0.0.0.0", "work"}, 2, "IPv4"},
		{"local IP needs an explicit host", []string{"tunnel", "local:192.168.1.10:udp"}, 2, "explicit remote host"},
		{"local tunnel requires a remote host", []string{"tunnel", "local"}, 2, ""},
		{"local UDP tunnel requires a remote host", []string{"tun", "local:udp"}, 2, ""},
		{"tunnel rejects two local endpoints", []string{"tunnel", "local:tcp", "local"}, 2, ""},
		{"tunnel rejects two remote endpoints", []string{"tunnel", "work", "other"}, 2, ""},
		{"tunnel protocol belongs on the source", []string{"tunnel", "local", "work:udp"}, 2, ""},
		{"home export needs a host", []string{"mount", "local"}, 2, ""},
		{"directory export needs a host", []string{"mount", "local:/srv"}, 2, ""},
		{"mount rejects two local endpoints", []string{"mount", "local", "local"}, 2, ""},
		{"mount rejects two remote endpoints", []string{"mount", "work", "other"}, 2, ""},
		{"mount rejects a remote path without a host", []string{"mount", ":~/file"}, 2, "invalid SSH destination"},
		{"bracketed IPv6 accepts a startup path", []string{"sh", "[::1]:/tmp"}, 1, "an interactive terminal is required"},
	} {
		run(tc, true)
	}
}
