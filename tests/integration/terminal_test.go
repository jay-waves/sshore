//go:build integration && (linux || windows)

package tests_test

import (
	"bufio"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func requireFile(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Fatalf("read %s: %q, %v", path, got, err)
	}
}

// Most markers are complete output lines. Prompts have no newline.
type terminalWait func(marker string, prompt ...bool) string

func connectedID(t *testing.T, wait terminalWait, host string) string {
	t.Helper()
	line := ansi.Strip(wait(" ("))
	_, tail, found := strings.Cut(line, "Connected "+host+":")
	fields := strings.Fields(tail)
	if !found || len(fields) == 0 || len(fields[0]) != 8 {
		t.Fatalf("missing shell ID in %q", line)
	}
	if _, err := strconv.ParseUint(fields[0], 16, 32); err != nil {
		t.Fatal(err)
	}
	return fields[0]
}

func terminalDialogue(t *testing.T, terminal io.ReadWriter, run func(send func(string), wait terminalWait)) string {
	t.Helper()
	reader := bufio.NewReader(terminal)
	var transcript strings.Builder
	// An escape-prefixed marker explicitly inspects a terminal control record.
	matches := func(line, marker string) bool {
		if strings.HasPrefix(marker, "\x1b") {
			return strings.Contains(line, marker)
		}
		return strings.Contains(ansi.Strip(line), marker)
	}
	// Prompts can stop drawing without a newline while they wait for input.
	wait := func(marker string, prompt ...bool) string {
		t.Helper()
		// CorePTY repaints can span many kilobytes without a newline.
		// Only strip ANSI when this byte could complete the marker.
		promptMode := len(prompt) > 0 && prompt[0] && marker != ""
		for {
			var line strings.Builder
			for {
				char, err := reader.ReadByte()
				if err != nil {
					t.Fatalf("waiting for %q: %v\n%s", marker, err, transcript.String())
				}
				line.WriteByte(char)
				transcript.WriteByte(char)
				if char == '\n' || promptMode && char == marker[len(marker)-1] && matches(line.String(), marker) {
					break
				}
			}
			if matches(line.String(), marker) {
				return line.String()
			}
		}
	}
	send := func(input string) {
		t.Helper()
		if _, err := io.WriteString(terminal, input); err != nil {
			t.Fatal(err)
		}
	}
	run(send, wait)
	// Drain any final output so a verbose child cannot block on the terminal.
	_, _ = io.Copy(&transcript, reader)
	return transcript.String()
}
