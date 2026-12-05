package log

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

// New writes one readable line per record, with UTC timestamps.
func New(out io.Writer) *slog.Logger {
	return slog.New(&handler{out: out, mu: new(sync.Mutex)})
}

type handler struct {
	out    io.Writer
	mu     *sync.Mutex
	attrs  []slog.Attr
	groups []string
}

func (h *handler) Enabled(_ context.Context, level slog.Level) bool { return level >= slog.LevelInfo }

func (h *handler) Handle(_ context.Context, record slog.Record) error {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s] [%s] %s", record.Time.UTC().Format(time.RFC3339), record.Level, escape(record.Message, false))
	for _, attr := range h.attrs {
		appendAttr(&b, attr, "")
	}
	record.Attrs(func(attr slog.Attr) bool { appendAttr(&b, attr, strings.Join(h.groups, ".")); return true })
	b.WriteByte('\n')
	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.out, b.String())
	return err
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
