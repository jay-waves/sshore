package termui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/jay-waves/sshore/internal/term"
	xterm "golang.org/x/term"
)

var ErrTerminalRequired = errors.New("an interactive terminal is required")

func HasLocalTerminal() bool {
	return xterm.IsTerminal(int(os.Stdin.Fd())) && xterm.IsTerminal(int(os.Stdout.Fd()))
}

// LocalConsole owns the screen while a command collects local input.
type LocalConsole struct {
	screen  term.InputState
	restore func() error
}

func RunLocalConsole(run func(*LocalConsole) error) (err error) {
	if !HasLocalTerminal() {
		return ErrTerminalRequired
	}
	var console LocalConsole
	if err := console.open(); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, console.Close()) }()
	return run(&console)
}

func (c *LocalConsole) open() error {
	restore, err := enableConsoleOutput(os.Stdout)
	if err != nil {
		return err
	}
	if err := c.screen.BeginConsole(os.Stdout); err != nil {
		return errors.Join(err, restore())
	}
	c.restore = restore
	return nil
}

// Close restores the terminal before a selected action takes ownership of it.
func (c *LocalConsole) Close() error {
	if c.restore == nil {
		return nil
	}
	err := errors.Join(c.screen.EndConsole(os.Stdout), c.restore())
	c.restore = nil
	return err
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

// ConfirmLocal takes fresh input on the client's terminal. Losing the scope of
// the request also closes the prompt, including while readline is waiting.
func ConfirmLocal(ctx context.Context, body, prompt string) (approved bool, err error) {
	err = RunLocalConsole(func(*LocalConsole) error {
		return WithLocalInput(ctx, func(input *Input) error {
			WriteConsoleBody(os.Stdout, body)
			line, err := input.Read(prompt, false)
			approved = err == nil && ConfirmYes(line)
			return err
		})
	})
	return approved && err == nil, err
}

// ItemReader supplies input for a filtered local selection.
type ItemReader interface {
	Read(string, bool) (string, error)
}

func ChooseItem(input ItemReader, names, labels []string, prompt, kind string) (int, error) {
	color := ColorEnabled(os.Stderr)
	visible := make([]bool, len(names))
	show := func(filter string) {
		filter = strings.ToLower(filter)
		matches := 0
		for i := range names {
			visible[i] = strings.Contains(strings.ToLower(labels[i]), filter)
			if visible[i] {
				id := Render(color, Accent, fmt.Sprintf("#%d", i+1))
				fmt.Fprintf(os.Stderr, "  %s  %s\n", id, CleanText(labels[i]))
				matches++
			}
		}
		if matches == 0 {
			fmt.Fprintln(os.Stderr, StatusLine(color, Warning, "No matches. / clears the filter."))
		}
	}
	show("")
	for {
		answer, err := input.Read(prompt, false)
		if err != nil {
			return -1, fmt.Errorf("%s selection cancelled: %w", kind, err)
		}
		answer = strings.TrimSpace(answer)
		if answer == "" {
			return -1, fmt.Errorf("%s selection cancelled", kind)
		}
		if strings.HasPrefix(answer, "/") {
			show(strings.TrimSpace(answer[1:]))
			continue
		}
		for i, name := range names {
			if visible[i] && answer == name {
				return i, nil
			}
		}
		n, err := strconv.Atoi(strings.TrimPrefix(answer, "#"))
		if strings.HasPrefix(answer, "#") && err == nil && n >= 1 && n <= len(names) && visible[n-1] {
			return n - 1, nil
		}
		fmt.Fprintln(os.Stderr, StatusLine(color, Warning, "Choose a listed #number or exact identity; /text filters."))
	}
}

// PathOptions controls local path selection. Validate applies the callers'
// endpoint-specific rules after parsing.
type PathOptions struct {
	Initial    string
	AllowEmpty bool
	Validate   func(string) (string, error)
}

// ReadPath prompts for a local path with editing and filename completion.
func (p *Input) ReadPath(prompt string, options PathOptions) (string, error) {
	if CleanText(options.Initial) != options.Initial {
		return "", fmt.Errorf("invalid suggested value")
	}
	for {
		line, err := p.ReadPrefilled(prompt, true, options.Initial)
		if err != nil {
			return "", err
		}
		if line == "" && options.AllowEmpty {
			return "", nil
		}
		path := line
		if line == "" || line != options.Initial {
			path, err = ParsePath([]byte(line))
		}
		if err == nil {
			path, err = options.Validate(path)
		}
		if err == nil {
			return path, nil
		}
		fmt.Fprintln(os.Stdout, StatusLine(ColorEnabled(os.Stdout), Warning, CleanText(err.Error())))
	}
}
