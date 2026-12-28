//go:build integration

package tests_test

import (
	"os"
	"os/exec"
	"path/filepath"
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

func TestCLI(t *testing.T) {
	binary := integrationClient(t)
	for _, tc := range []struct {
		name     string
		args     []string
		status   int
		allowLog bool
	}{
		{"mounted directory help needs no live mount", []string{"sh", "./not-mounted:", "--help"}, 0, false},
		{"removed global quick help", []string{"--tldr"}, 2, false},
		{"removed command quick help", []string{"sh", "--tldr"}, 2, false},
		{"invalid retention fails before shell lookup", []string{"detach", "--ttl", "0s"}, 2, false},
		{"unknown command fails before reading state", []string{"unknown-command"}, 2, false},
		{"SSH agent forwarding is explicitly disabled", []string{"ping", "work", "-A"}, 2, false},
		{"SSH port conflicts with -o Port", []string{"a", "work", "-p", "2222", "-o", "Port=22"}, 2, false},
		{"local scope rejects SSH options", []string{"attach", "-p2222"}, 2, false},
		{"kill batch validates every selector before reading task state", []string{"kill", "aabbcc", "known-name"}, 2, false},
		{"shell rejects conflicting PTY modes", []string{"sh", "work", "-tt", "-T", "--", "uptime"}, 2, false},
		{"screen requires a PTY", []string{"screen", "-T", "--", "echo"}, 2, false},
		{"screen cannot break away", []string{"screen", "--breakaway", "--", "echo"}, 2, false},
		{"screen rejects detach retention", []string{"screen", "--ttl", "1h"}, 2, false},
		{"breakaway rejects a remote host", []string{"sh", "work", "--breakaway", "--", "uptime"}, 2, false},
		{"shutdown accepts one account", []string{"kill", "--all", "one", "two"}, 2, false},
		{"empty host cannot become a local shutdown", []string{"kill", "--all", "--", ""}, 2, false},
		{"reset requires daemon shutdown scope", []string{"kill", "work", "--reset"}, 2, false},
		{"virtual destinations cannot recurse", []string{"tunnel", "work:127.9.0.12:udp"}, 2, true},
		{"tunnels reject a wildcard address", []string{"tunnel", "local:0.0.0.0", "work"}, 2, true},
		{"local tunnel requires a remote host", []string{"tunnel", "local"}, 2, true},
		{"home export needs a host", []string{"mount", "local"}, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "ssho")
			t.Setenv("SSHO_HOME", state)
			t.Setenv("SSHO_ID", "")
			cmd := exec.CommandContext(t.Context(), binary, tc.args...)
			out, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.status {
				t.Fatalf("%v expected exit %d, got %v\n%s", tc.args, tc.status, err, out)
			}
			entries, err := os.ReadDir(state)
			if os.IsNotExist(err) {
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !tc.allowLog {
				t.Fatal("parsing created account state")
			}
			for _, entry := range entries {
				// Destination validation can log a rejection before creating a task.
				if entry.Name() != "logs" || !entry.IsDir() {
					t.Errorf("unexpected account state: %s", entry.Name())
				}
			}
		})
	}
}
