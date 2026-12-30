package sshfront

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/term"
	"golang.org/x/crypto/ssh"
	xterm "golang.org/x/term"
)

func Plain(ctx context.Context, session *ssh.Session, host string, argv []string, redirected bool) (int, error) {
	defer session.Close()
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
	stream, err := session.StdinPipe()
	if err != nil {
		return 1, err
	}
	session.Stdout, session.Stderr = os.Stdout, os.Stdout
	name := os.Getenv("TERM")
	if name == "" || name == "dumb" {
		name = "xterm-256color"
	}
	if err = session.RequestPty(name, rows, cols, ssh.TerminalModes{ssh.ECHO: 1, ssh.TTY_OP_ISPEED: 14400, ssh.TTY_OP_OSPEED: 14400}); err != nil {
		return 1, err
	}
	if len(argv) == 0 {
		err = session.Shell()
	} else {
		words := make([]string, len(argv))
		for i, arg := range argv {
			words[i] = sys.QuotePOSIX(arg)
		}
		err = session.Start("sh -lc " + sys.QuotePOSIX(strings.Join(words, " ")))
	}
	if err != nil {
		return 1, err
	}
	if redirected || !xterm.IsTerminal(input) || !xterm.IsTerminal(output) {
		go func() { _, _ = io.Copy(stream, os.Stdin); _ = stream.Close() }()
	} else {
		restore, err := term.RawConsole()
		if err != nil {
			return 1, err
		}
		defer func() { restore(); _ = term.FlushInput() }()
		defer term.SetTitle("ssho: " + host)()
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
		}()
	}
	err = session.Wait()
	if ctx.Err() != nil {
		return 130, ctx.Err()
	}
	if err == nil {
		return 0, nil
	}
	if exit, ok := errors.AsType[*ssh.ExitError](err); ok && exit.Signal() == "" {
		return exit.ExitStatus(), nil
	}
	return 255, err
}
