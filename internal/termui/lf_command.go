package termui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"

	"github.com/chzyer/readline"
	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/dirlist"
	"github.com/jay-waves/sshore/internal/shell"
)

// The picker owns the terminal. Give readline one decoded key at a time so
// commands and navigation can share a keyboard read without losing typeahead.
type lfCommandInput struct {
	ctx     context.Context
	input   <-chan KeyInput
	decoder *keyDecoder
	err     error
}

func (r *lfCommandInput) Read(p []byte) (int, error) {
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
			case 0, keyUp, keyDown, readline.CharCtrlZ:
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

func readLFCommand(ctx context.Context, out io.Writer, input <-chan KeyInput, decoder *keyDecoder, row int, entries []dirlist.Entry) (string, error) {
	if _, err := fmt.Fprintf(out, "\x1b[%d;1H\x1b[2K\x1b[?25h", row); err != nil {
		return "", err
	}
	noop := func() error { return nil }
	keys := &lfCommandInput{ctx: ctx, input: input, decoder: decoder}
	completion := &lfNameCompletion{entries: entries}
	editor, err := readline.NewEx(&readline.Config{
		Prompt: ":", Stdin: io.NopCloser(keys), Stdout: out, Stderr: out,
		AutoComplete: completion, Listener: readline.FuncListener(completion.changed),
		HistoryLimit: -1, DisableAutoSaveHistory: true, UniqueEditLine: true,
		ForceUseInteractive: true, FuncMakeRaw: noop, FuncExitRaw: noop,
		FuncGetWidth: func() int { return terminalSize().width }, FuncOnWidthChanged: func(func()) {},
	})
	if err != nil {
		return "", err
	}
	line, err := editor.Readline()
	if errors.Is(err, readline.ErrInterrupt) || errors.Is(err, io.EOF) {
		line, err = "", nil
	}
	return line, errors.Join(editor.Close(), ctx.Err(), keys.err, err)
}

// All filesystem operands are entry names in the active directory.
func lfCommand(o LFOptions, dir, line string) (focus, notice string, err error) {
	cmd, arg, _ := strings.Cut(strings.TrimSpace(line), " ")
	switch cmd {
	case "":
		return "", "", nil
	case "pwd":
		if arg != "" {
			return "", "", errors.New("Usage: pwd")
		}
		return "", o.displayPath(dir), nil
	case "mkdir", "mv":
		if o.archive != nil {
			return "", "", errors.New("Archive is read-only")
		}
	default:
		return "", "", fmt.Errorf("Unknown command %q; use pwd, mkdir or mv", cmd)
	}
	if cmd == "mkdir" {
		name := strings.TrimLeft(arg, " ")
		if strings.HasPrefix(name, `"`) || strings.HasPrefix(name, "'") && strings.HasSuffix(name, "'") {
			args, err := shell.ParseCommand(name)
			if err != nil {
				return "", "", err
			}
			if len(args) != 1 {
				return "", "", errors.New("Usage: mkdir NAME")
			}
			name = args[0]
		}
		if e := files.ValidateName(name); e != nil {
			return "", "", e
		}
		path := o.Join(dir, name)
		return path, "", o.Mkdir(path, 0755)
	}
	args, e := shell.ParseCommand(arg)
	if e != nil {
		return "", "", e
	}
	if len(args) != 2 {
		return "", "", errors.New("Usage: mv SOURCE DESTINATION")
	}
	for _, name := range args {
		if e := files.ValidateName(name); e != nil {
			return "", "", e
		}
	}
	dest := o.Join(dir, args[1])
	return dest, "", o.browse.rename(o, o.Join(dir, args[0]), dest)
}

// Cycle whole names from the active pane. Replacing the argument lets Tab add
// quotes around a name with spaces even when the user started typing unquoted.
type lfNameCompletion struct {
	entries []dirlist.Entry
	pathCompletion
}

func (c *lfNameCompletion) Do(line []rune, pos int) ([][]rune, int) {
	if len(c.candidates) > 0 {
		c.cycle()
		return nil, 0
	}
	if pos != len(line) {
		return nil, 0
	}
	command, _, ok := strings.Cut(string(line), " ")
	if !ok || (command != "mv" && command != "mkdir") {
		return nil, 0
	}
	start := len(command) + 1
	for start < pos && line[start] == ' ' {
		start++
	}
	source := command == "mv"
	if source {
		quote := rune(0)
		for i := start; i < pos; i++ {
			r := line[i]
			if quote != 0 {
				if r == quote {
					quote = 0
				}
			} else if i == start && (r == '"' || r == '\'') {
				quote = r
			} else if unicode.IsSpace(r) {
				if !source {
					return nil, 0
				}
				source = false
				for i+1 < pos && unicode.IsSpace(line[i+1]) {
					i++
				}
				start = i + 1
			}
		}
	}
	prefix := string(line[start:])
	if len(prefix) > 0 && (prefix[0] == '"' || prefix[0] == '\'') {
		prefix = strings.Trim(prefix, prefix[:1])
	}
	for _, entry := range c.entries {
		if !strings.HasPrefix(entry.Name, prefix) || files.ValidateName(entry.Name) != nil {
			continue
		}
		name := shell.FormatCommand([]string{entry.Name})
		if source {
			name += " "
		}
		c.candidates = append(c.candidates, []rune(name))
	}
	if len(c.candidates) > 0 {
		c.line, c.pos, c.selected = append([]rune(nil), line[:start]...), start, -1
		c.cycle()
	}
	return nil, 0
}

func (c *lfNameCompletion) changed(_ []rune, _ int, key rune) ([]rune, int, bool) {
	if key == readline.CharTab && c.pending != nil {
		return c.pending, c.pendingPos, true
	}
	c.pathCompletion = pathCompletion{}
	return nil, 0, false
}
