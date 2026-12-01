package termui

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	xterm "golang.org/x/term"
)

type screenSize struct{ width, height int }

func terminalSize() screenSize {
	w, h, err := xterm.GetSize(int(os.Stdout.Fd()))
	if err != nil || w <= 0 || h <= 0 {
		return screenSize{80, 24}
	}
	return screenSize{w, h}
}

func watchScreenSize(ctx context.Context) (screenSize, <-chan screenSize) {
	notifier := uv.NewSizeNotifier(os.Stdout)
	var tick <-chan time.Time
	var stop func()
	if err := notifier.Start(); err == nil {
		stop = func() { notifier.Stop() }
	} else {
		// Windows has no SIGWINCH. Its console is also used by the attached shell.
		timer := time.NewTicker(100 * time.Millisecond)
		tick, stop = timer.C, timer.Stop
	}
	initial := terminalSize()
	changes := make(chan screenSize)
	go func() {
		defer stop()
		size := initial
		for {
			select {
			case <-ctx.Done():
				return
			case <-notifier.C:
			case <-tick:
			}
			for next := terminalSize(); next != size; next = terminalSize() {
				select {
				case changes <- next:
					size = next
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return initial, changes
}

var highlight = lipgloss.NewStyle().Inline(true).Reverse(true)

func machineTabs(color bool, hosts [2]string, active string) string {
	var labels [2]string
	for i, host := range hosts {
		label := " " + CleanText(host) + " "
		if host == active {
			labels[i] = highlight.Render(label)
		} else {
			labels[i] = Render(color, Muted, label)
		}
	}
	return strings.Join(labels[:], " ")
}

// Shortcut groups use two spaces between commands and one after the key.
func shortcutLine(color bool, line string) string {
	if !color {
		return line
	}
	groups := strings.Split(line, "  ")
	for i, group := range groups {
		key, label, _ := strings.Cut(group, " ")
		groups[i] = Render(true, Heading, key) + " " + Render(true, Muted, label)
	}
	return strings.Join(groups, "  ")
}

type listScreen struct {
	rows  []string
	width int
}

// Paint only changed rows. Erasing to the right of each replacement removes
// old text without blanking the screen between keystrokes.
func (s *listScreen) paint(out io.Writer, width int, rows []string) error {
	full := len(rows) != len(s.rows) || width != s.width
	var update strings.Builder
	if full {
		update.WriteString("\x1b[0m\x1b[?25l")
	}
	for i, row := range rows {
		if full || row != s.rows[i] {
			fmt.Fprintf(&update, "\x1b[%d;1H%s\x1b[K", i+1, row)
		}
	}
	if update.Len() == 0 {
		return nil
	}
	if _, err := io.WriteString(out, update.String()); err != nil {
		return err
	}
	s.rows, s.width = rows, width
	return nil
}
