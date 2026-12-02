package termui

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
	"github.com/jay-waves/sshore/internal/files"
)

func browseContentResults(ctx context.Context, terminal pickerTerminal, decoder *keyDecoder, size *screenSize,
	resized <-chan screenSize, options LFOptions, dir, query string, color bool) (string, error) {
	type outcome struct {
		files.ContentResults
		err error
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan outcome, 1)
	go func() {
		matches, err := options.SearchContent(ctx, dir, query)
		result <- outcome{matches, err}
	}()
	var display listScreen
	var found outcome
	selected, first := 0, 0
	for {
		width, height := max(1, size.width), max(1, size.height)
		lines := make([]string, 0, height)
		trim := func(s string) string { return ansi.Truncate(s, width-1, "…") }
		if height > 1 {
			lines = append(lines, Render(color, Heading, trim("Find text: "+cleanSearchText(query))))
		}
		if height > 4 {
			location := dir
			if options.Host != "" {
				location = options.Host + " · " + location
			}
			lines = append(lines, trim(cleanSearchText(location)))
		}
		if height > 2 {
			status := "Searching…"
			if result == nil {
				switch {
				case found.err != nil:
					status = "Search failed: " + cleanSearchText(found.err.Error())
				case len(found.Matches) == 0:
					status = "No matches"
				default:
					status = fmt.Sprintf("Matches: %d", len(found.Matches))
				}
				if found.Limited {
					status += " · search limit reached"
				}
				if found.Unread {
					status += " · some paths could not be read"
				}
			}
			lines = append(lines, Render(color, Muted, trim(status)))
		}
		rows := height - len(lines) - 1
		first = max(selected-rows+1, min(first, selected))
		for index := first; len(lines) < height-1; index++ {
			row := ""
			if index < len(found.Matches) {
				hit := found.Matches[index]
				row = trim(fmt.Sprintf("%s:%d  %s", cleanSearchText(hit.Path), hit.Line, cleanSearchText(hit.Excerpt)))
				if index == selected {
					row = highlight.Styled(row)
				}
			}
			lines = append(lines, row)
		}
		hint := "Esc/q Back"
		if len(found.Matches) != 0 {
			hint += "  j/k Move  ↵ Reveal"
		}
		if err := display.paint(terminal.out, width, append(lines, lfShortcutLine(color, hint, width-1))); err != nil {
			return "", err
		}
		if key, ok := decoder.next(); ok {
			if key.pasted {
				continue
			}
			switch key.value {
			case 'q', 0x1b:
				return "", nil
			case 3:
				return "", context.Canceled
			case 'j', keyDown:
				selected = min(selected+1, max(0, len(found.Matches)-1))
			case 'k', keyUp:
				selected = max(0, selected-1)
			case '\n', 'l', keyRight:
				if len(found.Matches) != 0 {
					name := found.Matches[selected].Path
					if options.LocalFiles {
						name = filepath.FromSlash(name)
					}
					return options.Join(dir, name), nil
				}
			}
			continue
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-decoder.escape:
			decoder.finishEscape()
			return "", nil
		case *size = <-resized:
		case found = <-result:
			result = nil
		case event, ok := <-terminal.input:
			if !ok {
				return "", io.EOF
			}
			if event.Err != nil {
				return "", event.Err
			}
			decoder.pending = append(decoder.pending, event.Data...)
		}
	}
}

func cleanSearchText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return '\ufffd'
		}
		return r
	}, s)
}
