package termui

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/chzyer/readline"
	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/dirlist"
	"github.com/jay-waves/sshore/internal/shell"
)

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
