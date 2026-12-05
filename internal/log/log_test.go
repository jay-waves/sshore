package log

import (
	"bytes"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestLogUsesCompactText(t *testing.T) {
	var output bytes.Buffer
	New(&output).Info("Detached")
	pattern := regexp.MustCompile(`^\[[^]]+\] \[INFO\] Detached\n$`)
	if !pattern.MatchString(output.String()) {
		t.Fatalf("unexpected output %q", output.String())
	}
}

func TestHeaderColorsOnlyTimeAndLevel(t *testing.T) {
	record := slog.NewRecord(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), slog.LevelWarn, "message", 0)
	var output strings.Builder
	writeHeader(&output, record, true)
	want := "\x1b[38;5;103m[2026-01-02T03:04:05Z]\x1b[0m \x1b[38;5;179m[WARN]\x1b[0m message"
	if output.String() != want {
		t.Fatalf("unexpected colored header %q", output.String())
	}
}
