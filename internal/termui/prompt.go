package termui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"unicode"

	"github.com/chzyer/readline"
)

// The picker owns the terminal. Give readline one decoded key at a time so
// commands and navigation can share a keyboard read without losing typeahead.
type pickerLineInput struct {
	ctx     context.Context
	input   <-chan KeyInput
	decoder *keyDecoder
	err     error
}

func (r *pickerLineInput) Read(p []byte) (int, error) {
	for {
		if key, ok := r.decoder.next(); ok {
			c := key.value
			if key.pasted && !unicode.IsPrint(c) {
				continue
			}
			switch c {
			case keyLeft:
				c = readline.CharBackward
			case keyRight:
				c = readline.CharForward
			case readline.CharInterrupt:
				r.err = context.Canceled
			case 0x1b:
				c = readline.CharInterrupt
			case keyUp:
				c = readline.CharPrev
			case keyDown:
				c = readline.CharNext
			case 0, readline.CharCtrlZ:
				continue
			}
			return copy(p, string(c)), nil
		}
		select {
		case <-r.ctx.Done():
			r.err = r.ctx.Err()
		case <-r.decoder.escape:
			r.decoder.finishEscape()
			return copy(p, "\x03"), nil
		case event, ok := <-r.input:
			if !ok {
				r.err = io.EOF
			} else if event.Err != nil {
				r.err = event.Err
			} else {
				r.decoder.pending = append(r.decoder.pending, event.Data...)
				continue
			}
		}
		// Readline submits a partial buffer on EOF. Interrupt it on input loss.
		return copy(p, "\x03"), nil
	}
}

// Readline owns the last row while editing a search.
func readPickerLine(ctx context.Context, out io.Writer, input <-chan KeyInput, decoder *keyDecoder, prefix rune) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if _, err := fmt.Fprintf(out, "\x1b[%d;1H\x1b[2K\x1b[?25h", terminalSize().height); err != nil {
		return "", err
	}
	keys := &pickerLineInput{ctx: ctx, input: input, decoder: decoder}
	noop := func() error { return nil }
	cfg := &readline.Config{
		Prompt: string(prefix), Stdin: io.NopCloser(keys), Stdout: out, Stderr: out,
		HistoryLimit: -1, DisableAutoSaveHistory: true, UniqueEditLine: true, ForceUseInteractive: true,
		FuncMakeRaw: noop, FuncExitRaw: noop, FuncGetWidth: func() int { return terminalSize().width }, FuncOnWidthChanged: func(func()) {},
	}
	length := 0
	cfg.FuncFilterInputRune = func(key rune) (rune, bool) {
		if key == readline.CharDelete && length == 0 {
			return readline.CharInterrupt, true
		}
		return key, key != readline.CharTab
	}
	cfg.SetListener(func(line []rune, pos int, key rune) ([]rune, int, bool) {
		length = min(len(line), 1024)
		return line[:length], min(pos, length), len(line) > length
	})
	editor, err := readline.NewEx(cfg)
	if err != nil {
		return "", err
	}
	line, err := editor.Readline()
	if errors.Is(err, io.EOF) {
		err = readline.ErrInterrupt
	}
	closeErr := editor.Close()
	if failure := errors.Join(closeErr, ctx.Err(), keys.err); failure != nil {
		return "", failure
	}
	return line, err
}
