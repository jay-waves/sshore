package main

import (
	"io"
	"os"
	"time"

	"github.com/jay-waves/sshore/internal/term"
)

// attachmentDisplay owns the local view. Only the original remote output is
// observed for mode restoration, including when buffered console output returns.
type attachmentDisplay struct {
	out   io.Writer
	modes term.InputState
	echo  *term.LinePrediction
}

func newAttachmentDisplay(out io.Writer, cols int, predict bool) *attachmentDisplay {
	d := &attachmentDisplay{out: out}
	if predict {
		// The Connected notice ends in CRLF on stderr before the event loop starts.
		stdout, outErr := os.Stdout.Stat()
		stderr, errErr := os.Stderr.Stat()
		d.echo = term.NewLinePrediction(cols, outErr == nil && errErr == nil && os.SameFile(stdout, stderr))
	}
	return d
}

func (d *attachmentDisplay) output(data []byte) error {
	rendered := data
	if d.echo != nil {
		rendered = d.echo.Output(data, time.Now())
	}
	if err := writeFull(d.out, rendered); err != nil {
		return err
	}
	d.modes.Observe(data)
	return nil
}

func (d *attachmentDisplay) input(keys []term.KeyEvent, paste bool) error {
	if d.echo == nil {
		return nil
	}
	// A batch ending in a local shortcut hands the display to another UI.
	if paste || len(keys) != 1 || keys[0].Action != term.KeyNone {
		return d.reset()
	}
	return writeFull(d.out, d.echo.Input(keys[0].Data, time.Now()))
}

func (d *attachmentDisplay) reset() error {
	return writeFull(d.out, d.echo.Reset())
}

func (d *attachmentDisplay) tick(now time.Time) error {
	return writeFull(d.out, d.echo.Tick(now))
}

func (d *attachmentDisplay) resize(cols int) error {
	return writeFull(d.out, d.echo.Resize(cols))
}
