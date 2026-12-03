package termui

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"
)

const progressInterval = 200 * time.Millisecond

type progress struct {
	out      io.Writer
	terminal *os.File
	color    bool
	label    string
	total    int64
	start    time.Time
	at       time.Time
	bytes    int64
	rate     float64
}

// RunProgress displays progress while run updates the byte counter.
func RunProgress(out io.Writer, label string, total int64, run func(*atomic.Int64) error) error {
	if out == nil || out == io.Discard {
		return run(nil)
	}
	now := time.Now()
	p := &progress{out: out, label: CleanText(label), total: total, start: now, at: now}
	if f, ok := out.(*os.File); ok && os.Getenv("TERM") != "dumb" && term.IsTerminal(int(f.Fd())) {
		if restore, err := enableConsoleOutput(f); err == nil {
			p.terminal, p.color = f, ColorEnabled(f)
			defer func() {
				fmt.Fprint(f, "\r\x1b[2K")
				_ = restore()
			}()
			p.draw(0)
		}
	}
	var transferred atomic.Int64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(progressInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				p.update(transferred.Load())
			}
		}
	}()
	defer func() {
		close(stop)
		<-done
	}()
	return run(&transferred)
}

func (p *progress) update(done int64) {
	now := time.Now()
	elapsed := now.Sub(p.at)
	if elapsed <= 0 || p.terminal == nil && elapsed < time.Second {
		return
	}
	done = max(p.bytes, done)
	rate := float64(done-p.bytes) / elapsed.Seconds()
	if p.rate == 0 {
		p.rate = rate
	} else {
		p.rate = .3*rate + .7*p.rate
	}
	p.at, p.bytes = now, done
	if p.terminal != nil {
		p.draw(now.Sub(p.start))
	} else {
		fmt.Fprintf(p.out, "%s · %s\n", p.label, p.detail())
	}
}

func (p *progress) draw(elapsed time.Duration) {
	width, _, err := term.GetSize(int(p.terminal.Fd()))
	if err != nil || width <= 0 {
		width = 80
	}
	width-- // Leave the last column free to avoid a wrapped progress line.
	const cells = 12
	bar, percent := "", ""
	if p.total >= 0 {
		fraction := 1.0
		if p.total > 0 {
			fraction = min(1, float64(p.bytes)/float64(p.total))
		}
		filled := int(fraction * cells)
		bar = strings.Repeat("=", filled) + strings.Repeat("-", cells-filled)
		percent = fmt.Sprintf(" %3d%%", int(fraction*100))
	} else {
		position := int(elapsed/progressInterval) % (2*cells - 2)
		position = min(position, 2*cells-2-position)
		bar = strings.Repeat("-", position) + "=" + strings.Repeat("-", cells-position-1)
	}
	meter := Render(p.color, Info, "["+bar+"]"+percent) + " " + p.detail()
	labelWidth := max(12, width-ansi.StringWidth(meter)-1)
	line := ansi.Truncate(ansi.Truncate(p.label, labelWidth, "…")+" "+meter, width, "…")
	fmt.Fprintf(p.terminal, "\r\x1b[2K%s", line)
}

func (p *progress) detail() string {
	detail := FormatBytes(p.bytes)
	if p.total >= 0 {
		detail += "/" + FormatBytes(p.total)
		if p.bytes >= p.total {
			return detail + " · finishing"
		}
	}
	if p.rate >= 1 {
		detail += " · " + FormatBytes(int64(p.rate)) + "/s"
	}
	return detail
}

// FormatBytes formats a byte count in binary units.
func FormatBytes(size int64) string {
	for _, unit := range []struct {
		size  int64
		label string
	}{{1 << 30, "GiB"}, {1 << 20, "MiB"}, {1 << 10, "KiB"}} {
		if size >= unit.size {
			return fmt.Sprintf("%.1f %s", float64(size)/float64(unit.size), unit.label)
		}
	}
	return fmt.Sprintf("%d B", size)
}
