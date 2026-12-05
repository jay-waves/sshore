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

// The CLI must resolve help and reject invalid requests before touching account state.
func TestCLI(t *testing.T) {
	binary := os.Getenv("SSHORE_TEST_OPENSSH")
	if binary == "" {
		binary = os.Getenv("SSHORE_TEST_WINDOWS_CLIENT")
	}
	if binary == "" {
		t.Skip("set SSHORE_TEST_OPENSSH or SSHORE_TEST_WINDOWS_CLIENT to a built executable")
	}

	for _, tc := range []struct {
		name   string
		args   []string
		status int
		output string
	}{
		{"main help groups commands", nil, 0, "Account maintenance"},
		{"alias help", []string{"ps", "--help"}, 0, "Usage: sshore pstree"},
		{"mounted directory help needs no live mount", []string{"sh", "./not-mounted:", "--help"}, 0, "Usage: sshore shell"},
		{"go help shows the canonical start command", []string{"go", "--help"}, 0, "Usage: sshore start"},
		{"quick start prints examples", []string{"--tldr"}, 0, "sshore COMMAND --tldr"},
		{"alias prints examples for the canonical command", []string{"go", "--tldr"}, 0, "sshore start work --"},
		{"unknown command fails before reading state", []string{"unknown-command"}, 2, "unknown command: unknown-command"},
		{"help before invalid switch", []string{"kill", "--unrecognized", "--help"}, 0, "Usage: sshore kill"},
		{"help past SSH delimiter is an SSH argument", []string{"shell", "work", "--ssh", "--help"}, 2, "unsupported SSH option after --ssh"},
		{"duplicate SSH port", []string{"a", "work", "-p", "2222", "--ssh", "-o", "Port=22"}, 2, "-p cannot be combined"},
		{"port cannot be specified twice", []string{"sh", "work", "-p", "2222", "-p22"}, 2, "-p may only be specified once"},
		{"attached port value is validated", []string{"sh", "work", "-p65536"}, 2, "requires a port from 1 to 65535"},
		{"identity files can be repeated before and after the SSH delimiter", []string{"start", "-i", "first key", "-isecond-key", "--ssh", "-i", "third-key"}, 2, "local tasks do not accept SSH options"},
		{"jump requires a value before the next option", []string{"start", "work", "-J", "-p", "2222"}, 2, "missing value for -J"},
		{"remote shell accepts a host with an empty startup path", []string{"sh", "-F", "none", "work:"}, 1, "an interactive terminal is required"},
		{"program launch accepts a host with an empty startup path", []string{"start", "work:"}, 2, "start requires an interactive terminal"},
		{"empty local startup path selects the local account", []string{"sh", ":", "-F", "none"}, 2, "local tasks do not accept SSH options"},
		{"SSH config cannot be repeated across option blocks", []string{"sh", "work", "-F", "none", "--ssh", "-F", "other"}, 2, "-F cannot be combined"},
		{"local scope rejects SSH options", []string{"attach", "-p2222"}, 2, "local tasks do not accept SSH options"},
		{"cannot attach a typed selector", []string{"attach", "forward/485bad"}, 2, "attach expects a task ID, name or host"},
		{"cannot attach a scoped selector", []string{"attach", "work:485bad"}, 2, "invalid host"},
		{"cannot kill a scoped selector", []string{"kill", "work:485bad"}, 2, "kill requires"},
		{"kill batch validates every selector before reading task state", []string{"kill", "known-name", "work:485bad"}, 2, "kill requires"},
		{"creation name cannot be an ID", []string{"shell", "work", "--name", "db"}, 2, "reserved for task IDs"},
		{"a startup directory must be a path", []string{"shell", "work:editor"}, 2, "use --name for a task name"},
		{"go uses the same launch review as start", []string{"go"}, 2, "start requires an interactive terminal"},
		{"start rejects shell flags for an explicit program", []string{"start", "--no-profile", "--", "vim"}, 2, "require starting the default shell"},
		{"running a program requires the program command", []string{"sh", "work", "--", "uptime"}, 2, "use sshore go"},
		{"shell help documents --live-on", []string{"sh", "--help"}, 0, "--live-on"},
		{"go requires a managed terminal for --live-on", []string{"go", "work", "--live-on", "--", "uptime"}, 2, "requires -t or -tt"},
		{"go rejects conflicting PTY modes", []string{"go", "work", "-tt", "-T", "--", "uptime"}, 2, "mutually exclusive"},
		{"breakaway requires a program", []string{"go", "--breakaway"}, 2, "requires a local program"},
		{"breakaway rejects a managed PTY", []string{"go", "--breakaway", "-tt", "--", "uptime"}, 2, "without a PTY"},
		{"breakaway rejects a remote host", []string{"go", "work", "--breakaway", "--", "uptime"}, 2, "requires a local program"},
		{"remote startup directory may end in a literal colon", []string{"sh", "work:/srv/build:"}, 1, "an interactive terminal is required"},
		{"go requires a program for explicit PTY selection", []string{"go", "-t"}, 2, "PTY options require -- PROGRAM"},
		{"shutdown accepts one account", []string{"kill", "--all", "one", "two"}, 2, "unexpected argument: two"},
		{"empty host cannot become a local shutdown", []string{"kill", "--all", "--", ""}, 2, "empty argument"},
		{"reset requires daemon shutdown scope", []string{"kill", "work", "--reset"}, 2, "--reset requires --all"},
		{"file browser accepts at most one host", []string{"lf", "work", "other"}, 2, "unexpected argument"},
		{"port list takes a single host", []string{"lp", "work:", ":"}, 2, "unexpected argument"},
		{"port list rejects the attached client endpoint", []string{"lp", "::"}, 2, "SSH host"},
		{"file browser points scripts to copy", []string{"lf"}, 1, "use sshore copy"},
		{"port list works with redirected output", []string{"lp"}, 0, "PROCESS"},
		{"removed where command fails before reading state", []string{"where"}, 2, "unknown command: where"},
		{"reset help is read-only", []string{"kill", "--all", "--reset", "--help"}, 0, "--reset also clears"},
		{"install help is read-only", []string{"install", "--help"}, 0, "Usage: sshore install"},
		{"install rejects a remote path", []string{"install", "work:/usr/bin/sshore"}, 2, "install applies to this machine"},
		{"install apply requires an explicit local path", []string{"install", "--apply"}, 2, "requires :PATH"},
		{"installation requires an absolute local path", []string{"install", "--apply", ":relative"}, 2, "installation path must be absolute"},
		{"client endpoint requires an attached shell", []string{"cp", "./file", "::"}, 2, "requires an attached sshore shell"},
		{"copy rejects two SSH hosts before connecting", []string{"cp", "one:./file", "two:./file"}, 2, "different SSH hosts"},
		{"IPv6-shaped origin is rejected without an attachment", []string{"fwd", "3000", "::1"}, 2, "requires an attached sshore shell"},
		{"startup reserves IPv6-shaped origin", []string{"sh", "::1"}, 2, "select : or an SSH host"},
		{"bracketed IPv6 accepts a startup path", []string{"sh", "[::1]:/tmp"}, 1, "an interactive terminal is required"},
		{"bracketed IPv6 accepts a forward port", []string{"fwd", "[::1]:70000", ":"}, 2, "port must be an integer"},
		{"a relative directory cannot be an endpoint host", []string{"cp", "file", "..:"}, 2, "invalid endpoint host"},
		{"an SSH host named origin stays remote", []string{"sh", "origin:/tmp"}, 1, "an interactive terminal is required"},
		{"forward batch requires a target without a port", []string{"fwd", "100", "200", "::3000"}, 2, "require a target without a port"},
		{"reverse forward batch requires distinct source ports", []string{"fwd", "100", ":0100", "work:"}, 2, "duplicate source port"},
		{"forward batch requires a single source host", []string{"fwd", "work:100", "other:200", ":"}, 2, "must be on the same machine"},
		{"forward batch validates every source before startup", []string{"fwd", "work:100", "work:70000", ":"}, 2, "port must be an integer"},
		{"lf takes a bare SSH host", []string{"lf", ":"}, 2, "SSH host"},
		{"lf requires an attached shell for the origin operand", []string{"lf", "::"}, 1, "inside an sshore shell"},
		{"lf uses the existing connection for the origin operand", []string{"lf", "::", "--ssh", "-F", "none"}, 2, "uses the attached client connection"},
		{"lf rejects a host with a path", []string{"lf", "work:/tmp"}, 2, "SSH host"},
		{"mount requires a destination", []string{"mount", "work:~"}, 2, "not enough arguments"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state")
			t.Setenv("SSHORE_STATE_DIR", state)
			t.Setenv("SSHORE", "")
			cmd := exec.CommandContext(t.Context(), binary, tc.args...)
			output, err := cmd.CombinedOutput()
			status := 0
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				status = exit.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if status != tc.status || !strings.Contains(string(output), tc.output) {
				t.Fatalf("%v exited %d, expected %d with %q\n%s", tc.args, status, tc.status, tc.output, output)
			}
			if _, err := os.Stat(state); !os.IsNotExist(err) {
				t.Fatalf("parsing changed task state: %v", err)
			}
		})
	}
	t.Run("local copy handles literal paths and keeps existing files", func(t *testing.T) {
		dir := t.TempDir()
		source := "-source [literal].txt"
		if err := os.WriteFile(filepath.Join(dir, source), []byte("new"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, "tree"), 0700); err != nil {
			t.Fatal(err)
		}
		copyFile := func(args ...string) {
			t.Helper()
			cmd := exec.CommandContext(t.Context(), binary, append([]string{"cp"}, args...)...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("copy %v: %v\n%s", args, err, out)
			}
		}
		copyFile("--", source, "tree")
		requireFile(t, filepath.Join(dir, "tree", source), "new")
		copyFile("-r", "tree", "tree copy")
		target := filepath.Join(dir, "tree copy", source)
		requireFile(t, target, "new")
		if err := os.WriteFile(target, []byte("keep this"), 0600); err != nil {
			t.Fatal(err)
		}
		// Native cp versions differ on the exit status for skipped files.
		cmd := exec.CommandContext(t.Context(), binary, "cp", "--", source, "tree copy")
		cmd.Dir = dir
		_, _ = cmd.CombinedOutput()
		requireFile(t, target, "keep this")
	})
}
