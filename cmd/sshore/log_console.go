package main

import (
	"io"
	"os"

	"github.com/jay-waves/sshore/internal/termui"
	"github.com/rs/zerolog"
)

func consoleLog(out io.Writer) *zerolog.Logger {
	file, terminal := out.(*os.File)
	logger := zerolog.New(zerolog.ConsoleWriter{
		Out: out, NoColor: !terminal || !termui.ColorEnabled(file), TimeFormat: "01-02 15:04",
	}).With().Timestamp().Logger()
	return &logger
}

func taskLog(log *zerolog.Logger, kind, id string) *zerolog.Logger {
	if log == nil {
		return new(zerolog.Logger)
	}
	task := log.With().Str("kind", kind).Str("id", id).Logger()
	return &task
}
