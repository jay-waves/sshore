package log

import (
	"bytes"
	"regexp"
	"testing"
)

func TestLogUsesCompactText(t *testing.T) {
	var output bytes.Buffer
	New(&output).Info("Detached")
	pattern := regexp.MustCompile(`^\[[^]]+\] \[INFO\] Detached\n$`)
	if !pattern.MatchString(output.String()) {
		t.Fatalf("unexpected output %q", output.String())
	}
}
