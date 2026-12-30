package main

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
	if err != nil {
		return 1, err
	}
	return 0, nil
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

func runShell(a cliArguments) error {
	f := frame{Op: a.command}
	f.NoLogin = a.flags["--no-login"]
	f.NoProfile = a.flags["--no-profile"]
	if a.operand(0) != "" {
		return remote(a.operand(0), "", a.ssh, f)
	}
	if len(a.ssh) > 0 {
		return usage("SSH options require a host")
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
	if id := os.Getenv("SSHO_ID"); id != "" {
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
		file, err = localEndpoint(dir, create)
		if err == nil && (create || f.Op == "child" || f.Op == "attach") {
			f.Directory, err = os.Getwd()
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
