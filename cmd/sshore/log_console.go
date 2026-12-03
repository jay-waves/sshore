package main

import (
	"io"
	"os"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/termui"
	"github.com/rs/zerolog"
)

func init() {
	zerolog.TimestampFieldName = "t"
	zerolog.LevelFieldName = "l"
	zerolog.MessageFieldName = "m"
	zerolog.TimeFieldFormat = time.RFC3339
	zerolog.TimestampFunc = func() time.Time { return time.Now().UTC() }
}

func consoleLog(out io.Writer) *zerolog.Logger {
	file, terminal := out.(*os.File)
	return consoleLogTo(out, terminal && termui.ColorEnabled(file))
}

func consoleLogTo(out io.Writer, color bool) *zerolog.Logger {
	logger := zerolog.New(zerolog.ConsoleWriter{
		Out: out, NoColor: !color, TimeFormat: "01-02 15:04",
	}).With().Timestamp().Logger()
	return &logger
}

func taskLog(log *zerolog.Logger, id string) *zerolog.Logger {
	if log == nil {
		return new(zerolog.Logger)
	}
	task := log.With().Str("id", id).Logger()
	return &task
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
