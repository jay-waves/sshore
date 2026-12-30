package main

import (
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/jay-waves/sshore/internal/sys"
)

type programCommand struct {
	Directory string
	Argv      []string
}

func shellCommand(ctx context.Context, directory string, argv []string) (*exec.Cmd, error) {
	if len(argv) != 0 && argv[0] == "" {
		return nil, errors.New("expected a command")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	cwd, err = sys.ResolveStartupDirectory(cwd, directory)
	if err != nil {
		return nil, err
	}
	// This path runs a service command without a PTY.
	shell := os.Getenv("SHELL")
	if runtime.GOOS == "windows" {
		shell = cmp.Or(shell, os.Getenv("COMSPEC"), "cmd.exe")
	} else {
		shell = cmp.Or(shell, "/bin/sh")
	}
	cmd := exec.CommandContext(ctx, shell)
	cmd.Dir = cwd
	if len(argv) > 0 {
		name := strings.ToLower(filepath.Base(shell))
		command := argv[0]
		for _, arg := range argv[1:] {
			switch {
			case runtime.GOOS != "windows":
				command += " " + sys.QuotePOSIX(arg)
			case name == "cmd" || name == "cmd.exe":
				if arg == "" || strings.ContainsAny(arg, " \t\"&|<>^()") {
					arg = "\"" + strings.ReplaceAll(arg, "\"", "\\\"") + "\""
				}
				command += " " + arg
			default:
				command += " '" + strings.ReplaceAll(arg, "'", "''") + "'"
			}
		}
		switch {
		case runtime.GOOS == "windows" && (name == "cmd" || name == "cmd.exe"):
			sys.ConfigureCmd(cmd, command)
		case runtime.GOOS == "windows" && (strings.TrimSuffix(name, ".exe") == "pwsh" || strings.TrimSuffix(name, ".exe") == "powershell"):
			cmd.Args = append(cmd.Args, "-NoProfile", "-Command", command+"; exit $LASTEXITCODE")
		default:
			cmd.Args = append(cmd.Args, "-c", command)
		}
	}

	return cmd, nil
}

func commandResult(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	if exit, ok := errors.AsType[exitStatusError](err); ok && exit.ExitStatus() >= 0 {
		return exit.ExitStatus(), nil
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		if code := exit.ExitCode(); code >= 0 {
			return code, nil
		}
		if _, number := sys.ExitSignal(exit); number != 0 {
			return 128 + number, nil
		}
	}
	return 1, err
}

func (req programCommand) Run(ctx context.Context, input io.Reader, output, diagnostic io.Writer) error {
	cmd, err := shellCommand(ctx, req.Directory, req.Argv)
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = output, diagnostic
	if f, ok := input.(*os.File); ok {
		cmd.Stdin = f
		return cmd.Run()
	}
	// Wait must not join a read from the SSH channel. The caller sends
	// exit-status and closes the channel only after we return.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		defer stdin.Close()
		io.Copy(stdin, input)
	}()
	return cmd.Wait()
}
