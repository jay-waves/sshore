package main

import (
	"io"
	"log/slog"
	"strings"

	internalLog "github.com/jay-waves/sshore/internal/log"
)

func newLogger(out io.Writer) *slog.Logger { return internalLog.New(out) }

func consoleLog(out io.Writer) *slog.Logger { return newLogger(out) }

func consoleLogTo(out io.Writer, _ bool) *slog.Logger { return newLogger(out) }

func taskLog(log *slog.Logger, id string) *slog.Logger {
	if log == nil {
		return newLogger(io.Discard)
	}
	return log.With("id", id)
}

// Session notices can be written while a terminal is in raw mode.
type sessionNoticeOutput struct{ out io.Writer }

func (w sessionNoticeOutput) Write(p []byte) (int, error) {
	_, err := io.WriteString(w.out, "\r\n"+strings.ReplaceAll(string(p), "\n", "\r\n"))
	if err != nil {
		return 0, err
	}
	return len(p), nil
}
