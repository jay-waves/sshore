package main

import (
	"fmt"
	"log/slog"
	"os"

	logutil "github.com/jay-waves/sshore/internal/log"
)

var commandDebug bool

func debugf(format string, args ...any) {
	if commandDebug {
		logutil.NewAtLevel(os.Stderr, slog.LevelDebug).Debug(fmt.Sprintf(format, args...))
	}
}
