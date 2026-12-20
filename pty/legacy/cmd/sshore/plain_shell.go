package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"

	logutil "github.com/jay-waves/sshore/internal/log"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/term"
	"github.com/jay-waves/sshore/internal/tmux"
	"github.com/jay-waves/sshore/internal/wsl"
	cryptossh "golang.org/x/crypto/ssh"
	xterm "golang.org/x/term"
)

// errPlainRemoteShell asks the client to open an ordinary SSH PTY.
// The managed service was missing or rejected the protocol version.
var errPlainRemoteShell = errors.New("plain remote shell")

func canPlainRemoteShell(o options) bool {
	if o.local || o.reconnecting || o.pin || o.noLogin || o.noProfile || o.session != "" {
		return false
	}
	return o.command == "sh" || o.command == "shell"
}

func plainShellCause(err error) bool {
	return errors.Is(err, errRemoteServiceProtocol) || errors.Is(err, errRemoteServiceUnavailable)
}

func handoffPlainRemoteShell(o options) (bool, error) {
	if o.redirectedPTY || o.wslDistribution != "" || shellIDFromEnvironment() == 0 {
		return false, nil
	}
	executable, err := os.Executable()
	if err != nil {
		return true, err
	}
	argv := []string{executable, "daemon", "plain-shell-worker", o.host, o.sshDirectory,
		o.wslDistribution, strconv.Itoa(len(o.ssh))}
	argv = append(argv, o.ssh...)
	argv = append(argv, o.argv...)
	// The parent switches to a child attachment with shortcut parsing disabled.
	return handoffShell(options{command: "sh", local: true, noEscape: true,
		argv: argv})
}

func runPlainShellWorker(args []string) (int, error) {
	if len(args) < 4 {
		return 2, usage("invalid plain shell worker request")
	}
	sshCount, err := strconv.Atoi(args[3])
	if err != nil || sshCount < 0 || sshCount > len(args)-4 {
		return 2, usage("invalid plain shell worker SSH arguments")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	return runPlainRemoteShell(ctx, options{host: args[0], sshDirectory: args[1],
		wslDistribution: args[2], ssh: args[4 : 4+sshCount], argv: args[4+sshCount:], environment: os.Environ()})
}

func runPlainRemoteShell(ctx context.Context, o options) (int, error) {
	logutil.New(os.Stderr).Warn("Remote ssho is unavailable or incompatible. Starting a plain shell; detach, mount, and tunnel are unavailable.")
	if o.wslDistribution != "" {
		code, err := wsl.LaunchInteractive(o.wslDistribution, plainRemoteCommand(o.argv), true)
		if err != nil {
			return 1, err
		}
		return int(code), nil
	}
	connection := withSSHDiagnostics(sshConnectionOptions(o), os.Stderr, nil)
	client, err := sshio.Dial(ctx, connection)
	if err != nil {
		return 1, err
	}
	defer client.Close()
	session, err := client.NewSession()
	if err != nil {
		return 1, err
	}
	defer session.Close()
	cols, rows, err := xterm.GetSize(int(os.Stdout.Fd()))
	if err != nil {
		cols, rows, err = xterm.GetSize(int(os.Stdin.Fd()))
		if err != nil {
			cols, rows = 80, 24
		}
	}
	termName := tmux.EnvValue(os.Environ(), "TERM")
	if termName == "" || termName == "dumb" {
		termName = "xterm-256color"
	}
	modes := cryptossh.TerminalModes{cryptossh.ECHO: 1, cryptossh.TTY_OP_ISPEED: 14400, cryptossh.TTY_OP_OSPEED: 14400}
	if err := session.RequestPty(termName, rows, cols, modes); err != nil {
		return 1, fmt.Errorf("request remote PTY: %w", err)
	}
	session.Stdin = os.Stdin
	var resize chan term.ResizeEvent
	interactive := xterm.IsTerminal(int(os.Stdin.Fd())) && xterm.IsTerminal(int(os.Stdout.Fd()))
	if interactive && !o.redirectedPTY {
		restore, err := term.RawConsole()
		if err != nil {
			return 1, err
		}
		defer func() { restore(); _ = term.FlushInput() }()
		restoreTitle := term.SetTitle("ssho: " + shellDisplayEndpoint(o))
		defer restoreTitle()
		resize = make(chan term.ResizeEvent, 1)
		input, writer := io.Pipe()
		session.Stdin = input
		stop, err := term.StartShellKeyboard(ctx, func(data []byte, err error) {
			if err != nil {
				writer.CloseWithError(err)
				return
			}
			_, _ = writer.Write(data)
		}, resize)
		if err != nil {
			return 1, err
		}
		defer func() { input.Close(); stop() }()
	}
	session.Stdout = os.Stdout
	session.Stderr = os.Stderr
	command := plainRemoteCommand(o.argv)
	if command == "" {
		err = session.Shell()
	} else {
		err = session.Start(command)
	}
	if err != nil {
		return 1, err
	}
	if resize != nil {
		go watchPlainShellSize(ctx, session, cols, rows, resize)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- session.Wait() }()
	select {
	case <-ctx.Done():
		_ = session.Close()
		<-waitDone
		return 130, ctx.Err()
	case err = <-waitDone:
	}
	var exit *cryptossh.ExitError
	if errors.As(err, &exit) {
		return exit.ExitStatus(), nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

func plainRemoteCommand(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	words := make([]string, len(argv))
	for i, arg := range argv {
		words[i] = tmux.QuotePOSIX(arg)
	}
	return "sh -lc " + tmux.QuotePOSIX(strings.Join(words, " "))
}

func watchPlainShellSize(ctx context.Context, session *cryptossh.Session, cols, rows int, resize <-chan term.ResizeEvent) {
	for {
		// Check once after the SSH handshake in case the terminal changed during setup.
		c, r, err := xterm.GetSize(int(os.Stdout.Fd()))
		if err == nil && c > 0 && r > 0 && (c != cols || r != rows) {
			if session.WindowChange(r, c) != nil {
				return
			}
			cols, rows = c, r
		}
		select {
		case <-ctx.Done():
			return
		case <-resize:
		}
	}
}
