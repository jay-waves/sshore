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
