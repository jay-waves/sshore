package term

import (
	"strconv"
	"strings"
	"time"
)

const (
	slowEcho       = 30 * time.Millisecond
	echoTimeout    = 2 * time.Second
	maxPendingKeys = 128
)

// LinePrediction belongs to one foreground display. Events arrive in display order.
// Returned bytes are for the local terminal only. A nil predictor is transparent.
type LinePrediction struct {
	line      echoLine
	pending   []echoKey
	confirmed []byte // Known typed suffix of the authoritative row, excluding the prompt.
	deletion  []byte // Partial remote erase sequence, already delivered to the display.
	firstEcho time.Time
	trusted   bool
	slow      bool

	// The visible overlay replaces removed confirmed cells with drawn new cells.
	removed, drawn int
}

type echoKey struct {
	char byte
	sent time.Time
}

func NewLinePrediction(columns int, freshLine bool) *LinePrediction {
	e := &LinePrediction{}
	e.line.init(columns, freshLine)
	return e
}

func backspace(c byte) bool { return c == '\b' || c == 0x7f }

func echoEvidence(c byte) bool {
	// A mask or a blank can match even in a hidden field.
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// Input observes bytes accepted for forwarding, without delaying the real input.
func (e *LinePrediction) Input(data []byte, now time.Time) []byte {
	if e == nil || len(data) == 0 {
		return nil
	}
	if !e.line.atEnd() || len(e.pending)+len(data) > maxPendingKeys || e.expired(now) {
		return e.Reset()
	}
	// Ignore a printable non-probe, but a control key still ends this epoch.
	if !e.trusted && len(e.pending) == 0 && len(data) == 1 &&
		data[0] >= ' ' && data[0] <= '~' && !echoEvidence(data[0]) {
		return nil
	}
	column := e.line.column
	for _, key := range e.pending {
		if backspace(key.char) {
			column--
		} else {
			column++
		}
	}
	hasErase := false
	for _, c := range data {
		switch {
		case backspace(c):
			hasErase = true
			column--
			if column < e.line.column-len(e.confirmed) {
				return e.Reset()
			}
		case c >= ' ' && c <= '~':
			column++
			if column >= e.line.columns { // Delayed autowrap belongs to the real terminal.
				return e.Reset()
			}
		default:
			return e.Reset()
		}
		e.pending = append(e.pending, echoKey{char: c, sent: now})
	}
	if !e.trusted || !e.slow || len(e.deletion) != 0 {
		return nil
	}
	if hasErase {
		return e.paint(e.undo())
	}
	e.drawn += len(data)
	b := append([]byte("\x1b[4m"), data...)
	return append(b, "\x1b[24m"...)
}

// Output restores the real cursor before every remote write, even if the write
// contains only the first byte of a terminal control. All remote bytes survive.
func (e *LinePrediction) Output(data []byte, now time.Time) []byte {
	if e == nil || len(data) == 0 {
		return data
	}
	undo := e.undo()
	rest := data
	for len(rest) > 0 && len(e.pending) > 0 && !e.expired(now) {
		key := e.pending[0]
		if backspace(key.char) {
			e.deletion = append(e.deletion, rest[0])
			rest = rest[1:]
			complete, possible := matchDeletion(e.deletion)
			if !possible {
				e.forget()
				break
			}
			if !complete {
				continue
			}
			e.deletion = e.deletion[:0]
			e.line.column--
			e.line.end = e.line.column
			e.confirmed = e.confirmed[:len(e.confirmed)-1]
		} else {
			if rest[0] != key.char {
				break
			}
			rest = rest[1:]
			e.line.advance(1)
			e.confirmed = append(e.confirmed, key.char)
			if len(e.confirmed) > maxPendingKeys {
				e.confirmed = e.confirmed[1:]
			}
			if !e.trusted && echoEvidence(key.char) {
				// A shell marker identifies its line editor. Else require a second
				// key sent after we observed the first echo, so a single burst of
				// unrelated output cannot enable prediction at an unmarked prompt.
				e.trusted = e.line.marked || !e.firstEcho.IsZero() && key.sent.After(e.firstEcho)
				if e.firstEcho.IsZero() {
					e.firstEcho = now
				}
			}
		}
		delay := now.Sub(key.sent)
		e.slow = delay >= slowEcho || e.slow && delay >= slowEcho/2
		e.pending[0] = echoKey{}
		if len(e.pending) == 1 {
			e.pending = e.pending[:0]
		} else {
			e.pending = e.pending[1:]
		}
	}
	if len(rest) > 0 {
		if len(e.pending) > 0 || len(e.confirmed) > 0 || !e.firstEcho.IsZero() {
			e.forget()
		}
		e.line.observe(rest)
	}
	if len(undo) == 0 && (!e.trusted || !e.slow || len(e.pending) == 0 || len(e.deletion) != 0) {
		return data
	}
	return e.paint(append(undo, data...))
}

// Common PTY and readline erasures. An unfamiliar redraw goes straight through.
func matchDeletion(prefix []byte) (complete, possible bool) {
	for _, seq := range [...]string{"\b \b", "\b\x1b[K", "\x1b[D\x1b[K", "\x1b[1D\x1b[K"} {
		if strings.HasPrefix(seq, string(prefix)) {
			return len(seq) == len(prefix), true
		}
	}
	return false, false
}

func (e *LinePrediction) paint(dst []byte) []byte {
	if !e.trusted || !e.slow || len(e.deletion) != 0 {
		return dst
	}
	var text [maxPendingKeys]byte
	for _, key := range e.pending {
		switch {
		case !backspace(key.char):
			text[e.drawn] = key.char
			e.drawn++
		case e.drawn > 0:
			e.drawn--
		default:
			e.removed++
		}
	}
	dst = eraseCells(dst, e.removed)
	if e.drawn > 0 {
		dst = append(dst, "\x1b[4m"...)
		dst = append(dst, text[:e.drawn]...)
		dst = append(dst, "\x1b[24m"...)
	}
	return dst
}

func (e *LinePrediction) undo() []byte {
	dst := eraseCells(nil, e.drawn)
	if e.removed > 0 {
		dst = append(dst, e.confirmed[len(e.confirmed)-e.removed:]...)
	}
	e.removed, e.drawn = 0, 0
	return dst
}

func eraseCells(dst []byte, count int) []byte {
	if count == 0 {
		return dst
	}
	dst = append(dst, "\x1b["...)
	dst = strconv.AppendInt(dst, int64(count), 10)
	dst = append(dst, "D\x1b["...)
	dst = strconv.AppendInt(dst, int64(count), 10)
	return append(dst, 'X')
}

// Reset relinquishes the display to another UI or an unpredictable key.
func (e *LinePrediction) Reset() []byte {
	if e == nil {
		return nil
	}
	undo := e.undo()
	e.forget()
	e.line.invalidate()
	return undo
}

func (e *LinePrediction) Resize(columns int) []byte {
	if e == nil {
		return nil
	}
	e.line.columns = columns
	return e.Reset()
}

// Deadline is the next time Tick can change the display.
func (e *LinePrediction) Deadline() time.Time {
	if e == nil || len(e.pending) == 0 {
		return time.Time{}
	}
	delay := echoTimeout
	if e.trusted && !e.slow {
		delay = slowEcho
	}
	return e.pending[0].sent.Add(delay)
}

// Tick can reveal a proven prediction during a new lag spike, or withdraw it
// when the oldest outstanding key has stopped receiving timely feedback.
func (e *LinePrediction) Tick(now time.Time) []byte {
	if e == nil || len(e.pending) == 0 {
		return nil
	}
	if e.expired(now) {
		return e.Reset()
	}
	if e.trusted && !e.slow && now.Sub(e.pending[0].sent) >= slowEcho {
		e.slow = true
		return e.paint(nil)
	}
	return nil
}

func (e *LinePrediction) expired(now time.Time) bool {
	return len(e.pending) > 0 && now.Sub(e.pending[0].sent) >= echoTimeout
}

func (e *LinePrediction) forget() {
	// On a divergence, finish observing any already-forwarded erase prefix.
	e.line.observe(e.deletion)
	clear(e.pending)
	clear(e.confirmed)
	e.pending, e.confirmed, e.deletion = e.pending[:0], e.confirmed[:0], e.deletion[:0]
	e.firstEcho = time.Time{}
	e.trusted, e.slow, e.line.marked = false, false, false
}
