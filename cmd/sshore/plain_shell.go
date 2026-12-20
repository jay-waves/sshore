package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"

	logutil "github.com/jay-waves/sshore/internal/log"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/term"
	"github.com/jay-waves/sshore/internal/wsl"
	"github.com/jay-waves/sshore/pty"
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
		var words []string
		for _, arg := range o.argv {
			words = append(words, sys.QuotePOSIX(arg))
		}
		var command string
		if len(words) > 0 {
			command = "sh -lc " + sys.QuotePOSIX(strings.Join(words, " "))
		}
		code, err := wsl.LaunchInteractive(o.wslDistribution, command, true)
		if err != nil {
			return 1, err
		}
		return int(code), nil
	}
	path, err := nativeWorkerPath("ssho-pty")
	if err != nil {
		return 1, err
	}
	dest, err := sshio.ResolveDirectDestination(ctx, withSSHDiagnostics(sshConnectionOptions(o), os.Stderr, nil))
	if err != nil {
		return 1, err
	}
	args, secret, err := nativeSSHArgs(ctx, dest, promptSSHSecret)
	if err != nil {
		return 1, err
	}
	input, output := int(os.Stdin.Fd()), int(os.Stdout.Fd())
	cols, rows, err := xterm.GetSize(output)
	if err != nil || cols <= 0 || rows <= 0 {
		cols, rows, _ = xterm.GetSize(input)
		if cols <= 0 || rows <= 0 {
			cols, rows = 80, 24
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := pty.StartPlain(ctx, pty.Launch{
		Worker: path, Args: args, Command: o.argv, Secret: secret,
		Cols: cols, Rows: rows, Output: os.Stdout, Stderr: os.Stderr,
	})
	clear(secret)
	if err != nil {
		return 1, err
	}
	if o.redirectedPTY || !xterm.IsTerminal(input) || !xterm.IsTerminal(output) {
		go func() { _, _ = io.Copy(stream, os.Stdin); _ = stream.Close() }()
	} else {
		restore, err := term.RawConsole()
		if err != nil {
			return 1, err
		}
		defer func() { restore(); _ = term.FlushInput() }()
		defer term.SetTitle("ssho: " + o.host)()
		resize := make(chan term.ResizeEvent, 1)
		stop, err := term.StartShellKeyboard(ctx, func(data []byte, err error) {
			if len(data) > 0 {
				_, _ = stream.Write(data)
			}
			if err != nil {
				_ = stream.Close()
			}
		}, resize)
		if err != nil {
			return 1, err
		}
		defer func() { cancel(); stop() }()
		go func() {
			for {
				if c, r, err := xterm.GetSize(output); err == nil && c > 0 && r > 0 && (c != cols || r != rows) {
					if stream.Resize(c, r) != nil {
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
		}()
	}
	code, err := stream.Wait()
	if ctx.Err() != nil {
		return 130, ctx.Err()
	}
	return code, err
}
