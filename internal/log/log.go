package log

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/sys"
	"golang.org/x/term"
	"gopkg.in/natefinch/lumberjack.v2"
)

// New writes one readable line per record, with UTC timestamps.
func New(out io.Writer) *slog.Logger {
	return NewAtLevel(out, slog.LevelInfo)
}

// NewAtLevel writes records at or above minLevel using the standard ssho format.
func NewAtLevel(out io.Writer, minLevel slog.Level) *slog.Logger {
	var file *os.File
	terminal := out
	for {
		wrapper, ok := terminal.(interface{ Unwrap() io.Writer })
		if !ok {
			break
		}
		terminal = wrapper.Unwrap()
	}
	if f, ok := terminal.(*os.File); ok && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" && term.IsTerminal(int(f.Fd())) {
		file = f
	}
	return slog.New(&handler{out: out, terminal: file, minLevel: minLevel})
}

// Open creates a rotating writer. The caller holds the corresponding account lock.
func Open(path string) (*lumberjack.Logger, error) {
	if err := sys.EnsurePrivateStatePath(path, false); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return &lumberjack.Logger{Filename: path, MaxSize: 1, MaxBackups: 1}, nil
}

// WithID associates a task ID with records from logger.
func WithID(logger *slog.Logger, id string) *slog.Logger {
	if logger == nil {
		return New(io.Discard)
	}
	return logger.With("id", id)
}

var outputMu sync.Mutex

type handler struct {
	out      io.Writer
	terminal *os.File
	minLevel slog.Level
	attrs    []slog.Attr
	groups   []string
}

func (h *handler) Enabled(_ context.Context, level slog.Level) bool { return level >= h.minLevel }

func (h *handler) Handle(_ context.Context, record slog.Record) error {
	outputMu.Lock()
	defer outputMu.Unlock()
	color, restore := enableColor(h.terminal)
	defer restore()
	var b strings.Builder
	writeHeader(&b, record, color)
	for _, attr := range h.attrs {
		appendAttr(&b, attr, "")
	}
	record.Attrs(func(attr slog.Attr) bool { appendAttr(&b, attr, strings.Join(h.groups, ".")); return true })
	b.WriteByte('\n')
	_, err := io.WriteString(h.out, b.String())
	return err
}

func writeHeader(b *strings.Builder, record slog.Record, color bool) {
	stamp := record.Time.UTC().Format(time.RFC3339)
	if color {
		levelColor := "38;5;110"
		if record.Level >= slog.LevelError {
			levelColor = "38;5;174"
		} else if record.Level >= slog.LevelWarn {
			levelColor = "38;5;179"
		}
		fmt.Fprintf(b, "\x1b[38;5;103m[%s]\x1b[0m \x1b[%sm[%s]\x1b[0m %s", stamp, levelColor, record.Level, escape(record.Message, false))
	} else {
		fmt.Fprintf(b, "[%s] [%s] %s", stamp, record.Level, escape(record.Message, false))
	}
}

func appendAttr(b *strings.Builder, attr slog.Attr, prefix string) {
	attr.Value = attr.Value.Resolve()
	if attr.Equal(slog.Attr{}) {
		return
	}
	key := attr.Key
	if prefix != "" {
		key = prefix + "." + key
	}
	if attr.Value.Kind() == slog.KindGroup {
		for _, child := range attr.Value.Group() {
			appendAttr(b, child, key)
		}
		return
	}
	fmt.Fprintf(b, " %s=%s", key, escape(attr.Value.String(), true))
}

func escape(value string, quoteSpaces bool) string {
	if strings.ContainsAny(value, "\n\r\t\\\"") || (quoteSpaces && strings.Contains(value, " ")) {
		return strconv.Quote(value)
	}
	return value
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clone := *h
	clone.attrs = append([]slog.Attr(nil), h.attrs...)
	for _, attr := range attrs {
		if len(h.groups) != 0 {
			attr = slog.Group(strings.Join(h.groups, "."), attr)
		}
		clone.attrs = append(clone.attrs, attr)
	}
	return &clone
}

func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	clone := *h
	clone.groups = append(append([]string(nil), h.groups...), name)
	return &clone
}
