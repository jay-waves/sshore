package term

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
)

func TestLinePredictionReconcilesPartialEchoAtTheCursor(t *testing.T) {
	p := NewLinePrediction(40, true)
	now := time.Now()
	// Interpret the actual display bytes so a duplicate or an over-erased cell is observable.
	var row [40]byte
	cursor := 0
	screen := ansi.NewParser()
	screen.SetHandler(ansi.Handler{
		Print: func(r rune) { row[cursor] = byte(r); cursor++ },
		Execute: func(c byte) {
			if c == '\b' {
				cursor--
			}
		},
		HandleCsi: func(cmd ansi.Cmd, params ansi.Params) {
			n, _, _ := params.Param(0, 1)
			switch cmd {
			case 'D':
				cursor -= n
			case 'X':
				clear(row[cursor : cursor+n])
			case 'K':
				clear(row[cursor:])
			}
		},
	})
	show := func(data []byte, want string, at ...int) {
		t.Helper()
		for _, c := range data {
			screen.Advance(c)
		}
		col := len(want)
		if len(at) > 0 {
			col = at[0]
		}
		if got := strings.TrimRight(string(row[:]), "\x00"); got != want || cursor != col {
			t.Fatalf("display %q at column %d, want %q after %q", got, cursor, want, data)
		}
	}
	for _, part := range []string{"\x1b]63", "3;B\x1b", "\\"} {
		show(p.Output([]byte(part), now), "")
	}
	show(p.Output([]byte("$ "), now), "$ ")
	show(p.Input([]byte("g"), now), "$ ")
	show(p.Input([]byte("i"), now.Add(time.Millisecond)), "$ ")
	now = now.Add(slowEcho)
	show(p.Output([]byte("g"), now), "$ gi")
	show(p.Input([]byte("t"), now), "$ git")
	now = now.Add(slowEcho)
	show(p.Output([]byte("i"), now), "$ git")
	show(p.Output([]byte("t"), now), "$ git")
	show(p.Input([]byte{0x7f}, now), "$ gi")
	show(p.Input([]byte("p"), now), "$ gip")
	now = now.Add(slowEcho)
	// Readline can split its backspace and erase sequence over several reads.
	show(p.Output([]byte("\b"), now), "$ git", 4)
	show(p.Output([]byte("\x1b["), now), "$ git", 4)
	show(p.Output([]byte("K"), now), "$ gip")
	show(p.Output([]byte("p"), now), "$ gip")
	show(p.Input([]byte{0x7f}, now), "$ gi")
	show(p.Output([]byte("!"), now), "$ gip!")
	show(p.Input([]byte("y"), now), "$ gip!")
}

func TestPlainPromptLearnsAcrossRoundTripsAndPreviewsDuringALagSpike(t *testing.T) {
	p, now := NewLinePrediction(40, true), time.Now()
	p.Output([]byte("\x1b[38;2;4;8;0m远程> \x1b[39m"), now)
	p.Input([]byte("ab"), now)
	now = now.Add(slowEcho)
	p.Output([]byte("ab"), now)
	now = now.Add(time.Millisecond)
	if got := p.Input([]byte("c"), now); len(got) != 0 {
		t.Fatalf("a single matching burst enabled prediction: %q", got)
	}
	now = now.Add(time.Millisecond)
	p.Output([]byte("c"), now)
	if got := p.Input([]byte("d"), now); len(got) != 0 {
		t.Fatalf("fast echo produced a preview: %q", got)
	}
	if !p.Deadline().Equal(now.Add(slowEcho)) {
		t.Fatalf("unexpected slowEcho deadline: %v", p.Deadline())
	}
	if got := p.Tick(p.Deadline()); !bytes.Contains(got, []byte("d")) {
		t.Fatalf("verified key stayed invisible during a stall: %q", got)
	}
	if !p.Deadline().Equal(now.Add(echoTimeout)) {
		t.Fatalf("unexpected echoTimeout deadline: %v", p.Deadline())
	}
	if got := p.Tick(p.Deadline()); len(got) == 0 {
		t.Fatal("stalled preview remained on screen")
	}
	if !p.Deadline().IsZero() {
		t.Fatal("idle prediction still has a deadline")
	}
}

func TestLinePredictionNeedsVisibleSlowEchoOnAnOrdinaryRow(t *testing.T) {
	const prompt = "\x1b[?2004h$ "
	for _, tc := range []struct {
		name, prefix, key, reply string
		delay                    time.Duration
	}{
		{"unmarked prompt", "$ ", "g", "g", slowEcho},
		{"quick echo", prompt, "g", "g", time.Millisecond},
		{"silent field", prompt, "g", "", slowEcho},
		{"masked field", prompt, "*", "*", slowEcho},
		{"password prompt after submit", prompt + "\r\n\x1b[?2004lPassword: ", "s", "", slowEcho},
		{"alternate screen with its own editor", "\x1b[?1049h\r\n" + prompt, "g", "g", slowEcho},
		{"cursor inside existing text", "old content\r" + prompt, "g", "g", slowEcho},
		{"last terminal column", "\x1b[?2004h12345678", "g", "g", slowEcho},
		{"prompt with an ambiguous emoji sequence", "\x1b[?2004h👩‍💻> ", "g", "g", slowEcho},
		{"hidden terminal style", prompt + "\x1b[8m", "g", "g", slowEcho},
		{"partial control string", prompt + "\x1b]52;c;", "g", "g", slowEcho},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, now := NewLinePrediction(10, true), time.Now()
			p.Output([]byte(tc.prefix), now)
			if got := p.Input([]byte(tc.key), now); len(got) != 0 {
				t.Fatalf("initial key was displayed: %q", got)
			}
			p.Output([]byte(tc.reply), now.Add(tc.delay))
			if got := p.Input([]byte("s"), now.Add(tc.delay)); len(got) != 0 {
				t.Fatalf("unconfirmed field displayed input: %q", got)
			}
		})
	}
}

func TestLinePredictionWithdrawsOnEditingAndDisplayChanges(t *testing.T) {
	for name, interrupt := range map[string]func(*LinePrediction, time.Time) []byte{
		"return": func(p *LinePrediction, t time.Time) []byte { return p.Input([]byte("\r"), t) },
		"tab":    func(p *LinePrediction, t time.Time) []byte { return p.Input([]byte("\t"), t) },
		"paste":  func(p *LinePrediction, t time.Time) []byte { return p.Input([]byte("\x1b[200~abc"), t) },
		"resize": func(p *LinePrediction, _ time.Time) []byte { return p.Resize(20) },
		"switch": func(p *LinePrediction, _ time.Time) []byte { return p.Reset() },
		"stall":  func(p *LinePrediction, t time.Time) []byte { return p.Tick(t.Add(echoTimeout)) },
	} {
		t.Run(name, func(t *testing.T) {
			p, now := NewLinePrediction(40, false), time.Now()
			p.Output([]byte("\r\n\x1b[?2004h$ "), now)
			p.Input([]byte("a"), now)
			now = now.Add(slowEcho)
			p.Output([]byte("a"), now)
			if got := p.Input([]byte("b"), now); !bytes.Contains(got, []byte("b")) {
				t.Fatalf("missing preview: %q", got)
			}
			if got := interrupt(p, now); len(got) == 0 {
				t.Fatal("pending preview was left on screen")
			}
			p.Output([]byte("b"), now.Add(slowEcho)) // Late echo from the old prompt.
			if got := p.Input([]byte("secret"), now.Add(slowEcho)); len(got) != 0 {
				t.Fatalf("old echo re-enabled prediction: %q", got)
			}
		})
	}
}
