package termui

import (
	"context"
	"errors"
	"io"
	"os"

	"github.com/jay-waves/sshore/internal/term"
	xterm "golang.org/x/term"
)

var ErrTerminalRequired = errors.New("an interactive terminal is required")

func HasLocalTerminal() bool {
	return xterm.IsTerminal(int(os.Stdin.Fd())) && xterm.IsTerminal(int(os.Stdout.Fd()))
}

func prepareLocalInput() error {
	if !HasLocalTerminal() {
		return ErrTerminalRequired
	}
	term.ResetInputModes()
	return term.FlushInput()
}

// WithLocalInput gives one editor fresh terminal input and releases it on
// cancellation, including when the user is waiting at a prompt.
func WithLocalInput(ctx context.Context, run func(*Input) error) (err error) {
	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}
	if err := prepareLocalInput(); err != nil {
		return err
	}
	restore, err := term.RawConsole()
	if err != nil {
		return err
	}
	defer restore()

	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	input, err := NewInputFrom(reader)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, input.Close()) }()
	// Wake a blocked pipe write before joining the keyboard reader. The owner
	// is the only goroutine that closes the editor and restores terminal modes.
	keys, cancel := context.WithCancel(ctx)
	defer cancel()
	wake := context.AfterFunc(keys, func() { _ = writer.CloseWithError(keys.Err()) })
	defer wake()
	stop, err := term.StartKeyboard(keys, func(data []byte, err error) {
		defer clear(data)
		if len(data) != 0 {
			_, _ = writer.Write(data)
		}
		if err != nil {
			_ = writer.CloseWithError(err)
		}
	})
	if err != nil {
		return err
	}
	defer func() {
		cancel()
		_ = writer.Close()
		stop()
	}()
	err = run(input)
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}
