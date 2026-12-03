package main

import (
	"bytes"
	"regexp"
	"testing"
)

func TestConsoleLogUsesCompactText(t *testing.T) {
	var output bytes.Buffer
	consoleLog(&output).Info().Msg("Detached")
	pattern := regexp.MustCompile(`^[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2} INF Detached\n$`)
	if !pattern.MatchString(output.String()) {
		t.Fatalf("unexpected console output %q", output.String())
	}
}

func TestSessionNoticePreservesRawTerminalNewlines(t *testing.T) {
	var output bytes.Buffer
	consoleLogTo(sessionNoticeOutput{&output}, false).Info().Msg("Exited (code 130)\nNow in: calling terminal")
	pattern := regexp.MustCompile(`^\r\n[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2} INF Exited \(code 130\)\r\nNow in: calling terminal\r\n$`)
	if !pattern.MatchString(output.String()) {
		t.Fatalf("unexpected session notice %q", output.String())
	}
}
