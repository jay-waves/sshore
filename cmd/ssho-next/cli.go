package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jay-waves/sshore/internal/shellcmd"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/termui"
	"github.com/jay-waves/sshore/internal/wsl"
	xterm "golang.org/x/term"
)

var version = "dev"

func run(args []string) (int, error) {
	if len(args) == 0 {
		args = []string{"attach"}
	}
	if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		if len(args) == 1 {
			return 0, showHelp("", os.Stdout)
		}
		if len(args) != 2 {
			return 2, usage("expected help [COMMAND]")
		}
		args = []string{args[1], "--help"}
	}
	command, args := canonicalCommand(args[0]), args[1:]
	switch command {
	case "-V", "--version":
		if len(args) != 0 {
			return 2, usage("--version takes no arguments")
		}
		fmt.Println("ssho-next", version)
		return 0, nil
	}
	spec, ok := cliCommands[command]
	if !ok {
		return 2, usage("unknown command: %s", command)
	}
	parsed, err := spec.parse(args, command)
	if errors.Is(err, errHelp) {
		return 0, showHelp(command, os.Stdout)
	}
	if err != nil {
		return 2, err
	}

	err = spec.run(parsed)
	var invalid *usageError
	if errors.As(err, &invalid) {
		return 2, err
	}
	if errors.Is(err, context.Canceled) {
		return 130, nil
	}
	var exit interface{ ExitStatus() int }
	if errors.As(err, &exit) && exit.ExitStatus() >= 0 {
		return exit.ExitStatus(), nil
	}
	return shellcmd.Result(err)
}

type usageError struct{ message string }

func (e *usageError) Error() string { return e.message }

func usage(format string, args ...any) error { return &usageError{fmt.Sprintf(format, args...)} }

var errHelp = errors.New("help requested")

func runDaemonChild(cliArguments) error {
	err := daemon(true)
	if err != nil {
		fmt.Println(err)
	}
	return err
}

func shellTarget(raw string) (string, string, error) {
	if distro, path, ok := wsl.ParseUNC(raw); ok {
		return distro, path, nil
	}
	if sys.ValidStartupPath(raw) {
		return "", raw, nil
	}
	user, address, hasUser := strings.Cut(raw, "@")
	if !hasUser || strings.Contains(user, ":") {
		address = raw
		user = ""
	} else {
		user += "@"
	}
	if net.ParseIP(address) != nil {
		return raw, "", nil
	}
	host, path, _ := strings.Cut(address, ":")
	if strings.HasPrefix(address, "[") {
		ip, rest, ok := strings.Cut(address[1:], "]")
		if !ok || net.ParseIP(ip) == nil || rest != "" && !strings.HasPrefix(rest, ":") {
			return "", "", usage("invalid IPv6 destination")
		}
		host, path = ip, strings.TrimPrefix(rest, ":")
	}
	if path != "" && !sys.ValidStartupPath(path) {
		return "", "", usage("expected an absolute path, ./ or ../")
	}
	return user + host, path, nil
}

func runShell(a cliArguments) error {
	host, dir, err := shellTarget(a.operand(0))
	if err != nil {
		return err
	}
	if host == "" && len(a.ssh) > 0 {
		return usage("SSH options require a host")
	}
	if a.flags["--breakaway"] {
		if host != "" || len(a.argv) == 0 || a.mode == "-t" || a.mode == "-tt" || a.flags["--no-escape"] {
			return usage("--breakaway requires a local command without a PTY")
		}
		job, err := shellcmd.PrepareBreakaway(dir, a.argv)
		if err != nil {
			return err
		}
		return local(frame{Op: "breakaway", Breakaway: &job}, "")
	}
	wantPTY := a.command == "screen" || len(a.argv) == 0
	switch a.mode {
	case "-T":
		wantPTY = false
	case "-tt":
		wantPTY = true
	case "-t":
		wantPTY = xterm.IsTerminal(int(os.Stdin.Fd()))
		if !wantPTY {
			fmt.Fprintln(os.Stderr, "Pseudo-terminal will not be allocated because stdin is not a terminal.")
		}
	}
	if !wantPTY {
		if a.command == "screen" || a.flags["--no-escape"] || a.flags["--no-login"] || a.flags["--no-profile"] {
			return usage("terminal options require a PTY; use -tt with redirected input")
		}
		return execute(host, a.ssh, shellcmd.Command{Directory: dir, Argv: a.argv})
	}
	f := frame{Op: a.command, redirected: a.mode != "" && !termui.HasLocalTerminal(), noEscape: a.flags["--no-escape"]}
	f.Directory = dir
	f.Command = a.argv
	f.NoLogin = a.flags["--no-login"]
	f.NoProfile = a.flags["--no-profile"]
	if host != "" {
		return remote(host, "", a.ssh, f)
	}
	return local(f, "")
}

func runSSH(a cliArguments) error {
	target := a.operand(1)
	f := frame{Op: "attach"}
	if strings.HasPrefix(target, "shell/") {
		id, err := parseID(target)
		if err != nil {
			return err
		}
		f.ID = id
		target = ""
	}
	return remote(a.operand(0), target, a.ssh, f)
}

func runAttach(a cliArguments) error {
	f := frame{Op: "attach"}
	target := a.operand(0)
	if filepath.IsAbs(target) {
		return local(f, target)
	}
	if target != "" {
		id, err := parseID(target)
		if err != nil {
			return err
		}
		f.ID = id
	}
	return local(f, "")
}

func runKill(a cliArguments) error {
	if a.flags["--all"] {
		if len(a.operands) != 0 {
			return usage("kill --all takes no target")
		}
		return local(frame{Op: "shutdown"}, "")
	}
	id, err := parseID(a.operand(0))
	if err != nil {
		return err
	}
	return local(frame{Op: "kill", TaskRef: TaskRef{ID: id}}, "")
}

func runDetach(a cliArguments) error {
	id, err := parseID(os.Getenv("SSHO_ID"))
	if err != nil {
		return fmt.Errorf("detach requires a running shell")
	}
	return local(frame{Op: "pin", TaskRef: TaskRef{ID: id}, TTL: a.ttl}, "")
}

func local(f frame, path string) error {
	var err error
	if id := os.Getenv("SSHO_ID"); id != "" && !f.redirected && len(f.Command) == 0 {
		switch f.Op {
		case "shell", "screen":
			f.Persistent = f.Op == "screen"
			f.Op = "child"
		case "attach":
			if f.ID != 0 {
				f.Op = "switch"
			}
		}
		if f.Op == "child" || f.Op == "switch" {
			f.Source, err = parseID(id)
			if err != nil {
				return err
			}
		}
	}
	var file []byte
	if path != "" {
		file, err = os.ReadFile(path)
	} else {
		dir, err := stateDir()
		if err != nil {
			return err
		}
		create := f.Op == "shell" || f.Op == "screen" || f.Op == "attach" && f.ID == 0
		file, err = localEndpoint(dir, create || f.Op == "breakaway")
		if err == nil && (create || f.Op == "child" || f.Op == "attach") {
			cwd, e := os.Getwd()
			if e != nil {
				return e
			}
			f.Directory, err = sys.ResolveStartupDirectory(cwd, f.Directory)
			f.Env = os.Environ()
		}
	}
	if os.IsNotExist(err) && (f.Op == "shutdown" || f.Op == "list") {
		fmt.Println("No account daemon is running.")
		return nil
	}
	if err != nil {
		return err
	}
	if f.Op == "shutdown" {
		fmt.Fprint(os.Stderr, "Stop all shells? [y/N] ")
		answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if a := strings.TrimSpace(answer); a != "y" && a != "kill" {
			return nil
		}
	}
	return connect(file, (&net.Dialer{}).DialContext, &f)
}

func parseID(raw string) (uint32, error) {
	id, err := strconv.ParseUint(strings.TrimPrefix(raw, "shell/"), 16, 32)
	if err != nil || id == 0 {
		return 0, usage("invalid shell ID %q", raw)
	}
	return uint32(id), nil
}
