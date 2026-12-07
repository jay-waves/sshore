package main

import (
	"errors"
	"os"
	"strings"

	logutil "github.com/jay-waves/sshore/internal/log"
	"github.com/jay-waves/sshore/internal/sys"
)

// Overridden by release builds using -ldflags '-X main.version=...'.
var version = "dev"

// Set to "true" only when this release can communicate with older versions.
var backwardCompatible = "false"

func main() {
	code := 1
	err := sys.CheckHost()
	if err == nil {
		code, err = run(os.Args[1:])
	}
	if err != nil {
		for line := range strings.SplitSeq(err.Error(), "\n") {
			logutil.New(os.Stderr).Error(cleanText(line))
		}
		if _, ok := errors.AsType[*usageError](err); ok {
			code = 2
			logutil.New(os.Stderr).Info("Try 'ssho --help'.")
		} else if code == 0 {
			code = 1
		}
	}
	if code < 0 || code > 255 {
		code = 1
	}
	os.Exit(code)
}
