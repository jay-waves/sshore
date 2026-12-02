package term

import (
	"bytes"
	"image/color"
	"unicode"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
)

// Track the physical end of the authoritative row, independently of the
// speculative overlay. Unknown layouts resume after a new line or an erase.
type echoLine struct {
	parser               ansi.Parser
	columns, column, end int
	marked, alternate    bool
	underline, concealed bool
	cleared              bool
}

func (l *echoLine) init(columns int, freshLine bool) {
	l.columns = columns
	if !freshLine {
		l.invalidate()
	}
	l.parser.SetParamsSize(32)
	l.parser.SetDataSize(32)
	l.parser.SetHandler(ansi.Handler{
		Print: func(r rune) {
			// Common wide characters in prompts have a stable cell width. Leave
			// ambiguous widths and multi-codepoint emoji to the user's terminal.
			if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) {
				l.advance(ansi.StringWidth(string(r)))
			} else {
				l.invalidate()
			}
		},
		Execute: l.control,
		HandleEsc: func(cmd ansi.Cmd) {
			if cmd != '\\' { // String terminator.
				l.invalidate()
			}
		},
		HandleCsi: l.csi,
		HandleOsc: l.osc,
		HandleDcs: func(ansi.Cmd, ansi.Params, []byte) { l.invalidate() },
		HandleApc: func([]byte) { l.invalidate() },
	})
}

func (l *echoLine) invalidate() {
	l.column, l.end, l.marked, l.cleared = -1, -1, false, false
}

func (l *echoLine) atEnd() bool {
	return l.parser.State() == parser.GroundState && !l.underline && !l.concealed && !l.alternate &&
		l.column >= 0 && l.column == l.end && (l.column > 0 || l.marked)
}

func (l *echoLine) advance(width int) {
	l.cleared = false
	if l.column >= 0 {
		l.column += width
		if l.column >= l.columns {
			l.invalidate()
		} else {
			l.end = max(l.end, l.column)
		}
	}
}

func (l *echoLine) observe(data []byte) {
	for len(data) > 0 {
		if l.parser.State() == parser.GroundState {
			n := 0
			for n < len(data) && data[n] >= ' ' && data[n] <= '~' {
				n++
			}
			if n > 0 {
				l.advance(n)
				data = data[n:]
				continue
			}
		}
		l.parser.Advance(data[0])
		data = data[1:]
	}
}

func (l *echoLine) control(c byte) {
	switch c {
	case '\r':
		if l.column < 0 {
			l.end = l.columns // A carriage return does not erase an unknown row.
		}
		l.column, l.marked = 0, false
	case '\n':
		l.end, l.marked = l.column, false
	case '\b':
		if l.column > 0 {
			l.column--
		}
	case '\a':
	default:
		l.invalidate()
	}
}

func (l *echoLine) csi(cmd ansi.Cmd, params ansi.Params) {
	first, _, _ := params.Param(0, 0)
	switch {
	case cmd == 'm':
		l.style(params)
	case cmd == 'K' && len(params) <= 1 && first == 0:
		l.end = l.column
	case cmd == 'J' && len(params) == 1 && first == 2:
		l.end, l.cleared = l.column, true
	case cmd == 'H' || cmd == 'f':
		col, _, _ := params.Param(1, 1)
		l.column = min(max(1, col), l.columns) - 1
		l.end, l.marked = l.columns, false
		if l.cleared {
			l.end = l.column
		}
	case cmd.Prefix() == '?' && cmd.Intermediate() == 0 && (cmd.Final() == 'h' || cmd.Final() == 'l'):
		on := cmd.Final() == 'h'
		for _, param := range params {
			switch param.Param(0) {
			case 47, 1047, 1049:
				l.alternate = on
				l.invalidate()
			case 2004:
				// Readline enables bracketed paste when it opens its line editor.
				l.marked = on && !l.alternate
			case 25, 2026: // Cursor visibility and synchronized output.
			default:
				l.invalidate()
			}
		}
	default:
		l.invalidate()
	}
}

// A preview inherits the shell's colors. Only underline and conceal affect
// whether we can add a visible underline and restore the original rendition.
func (l *echoLine) style(params ansi.Params) {
	if len(params) == 0 {
		l.underline, l.concealed = false, false
	}
	for i := 0; i < len(params); i++ {
		switch params[i].Param(0) {
		case 0:
			l.underline, l.concealed = false, false
		case 4, 21:
			l.underline = true
		case 24:
			l.underline = false
		case 8, 28:
			l.concealed = params[i].Param(0) == 8
		case 38, 48, 58:
			var value color.Color
			n := ansi.ReadStyleColor(params[i:], &value)
			if n == 0 {
				l.underline = true
				return
			}
			i += n - 1
		}
		for i < len(params)-1 && params[i].HasMore() {
			i++
		}
	}
}

func (l *echoLine) osc(cmd int, data []byte) {
	if cmd == 133 || cmd == 633 {
		_, field, _ := bytes.Cut(data, []byte(";"))
		mark, _, _ := bytes.Cut(field, []byte(";"))
		switch string(mark) {
		case "B":
			l.marked = !l.alternate
		case "A", "C", "D":
			l.marked = false
		}
	}
}
