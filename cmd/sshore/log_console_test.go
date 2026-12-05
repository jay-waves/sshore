package main

import (
	"bytes"
	"regexp"
	"testing"
)

func TestConsoleLogUsesCompactText(t *testing.T) {
	var output bytes.Buffer
	consoleLog(&output).Info("Detached")
	pattern := regexp.MustCompile(`^\[[^]]+\] \[INFO\] Detached\n$`)
	if !pattern.MatchString(output.String()) {
		t.Fatalf("unexpected console output %q", output.String())
	}
}

func TestSessionNoticePreservesRawTerminalNewlines(t *testing.T) {
	var output bytes.Buffer
	consoleLogTo(sessionNoticeOutput{&output}, false).Info("Exited (code 130)\nNow in: calling terminal")
	pattern := regexp.MustCompile(`^\r\n\[[^]]+\] \[INFO\] "Exited \(code 130\)\\nNow in: calling terminal"\r\n$`)
	if !pattern.MatchString(output.String()) {
		t.Fatalf("unexpected session notice %q", output.String())
	}
}
