package termui

import (
	"bytes"
	"strings"
	"testing"
)

func TestLogPrefix(t *testing.T) {
	var out bytes.Buffer
	Log(&out, "a1b2c3", Info, "started")
	Log(&out, "", Error, "failed")
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 2 ||
		!strings.HasSuffix(lines[0], "] [info] [a1b2c3] started") ||
		!strings.HasSuffix(lines[1], "] [error] failed") {
		t.Fatalf("unexpected log output: %q", out.String())
	}
}

func TestTaskLogPrefixAndRelay(t *testing.T) {
	var out bytes.Buffer
	TaskLog(&out, "shell", "47365f", Info, "Detached")
	line := out.String()
	if !strings.HasSuffix(line, "] [info] [shell] [47365f] Detached\n") {
		t.Fatalf("unexpected task log: %q", line)
	}
	out.Reset()
	Log(&out, "", Info, "%s", line)
	if out.String() != line {
		t.Fatalf("relaying a formatted line changed it: %q", out.String())
	}
}

func TestConsoleStyleFiltering(t *testing.T) {
	const input = "\x1b[1;36mheader\x1b[m \x1b[2J \x1b]0;title\a"
	plain := cleanConsoleLine(input, false)
	if strings.ContainsRune(plain, '\x1b') || !strings.Contains(plain, "header") {
		t.Fatalf("plain: %q", plain)
	}
	styled := cleanConsoleLine(input, true)
	if !strings.Contains(styled, "\x1b[1;36mheader\x1b[m") || strings.Contains(styled, "\x1b[2J") || strings.Contains(styled, "\x1b]") {
		t.Fatalf("styled: %q", styled)
	}
	if !strings.HasSuffix(styled, "\x1b[m") {
		t.Fatalf("styled line must end with a reset: %q", styled)
	}
	if got := cleanConsoleLine("\x1b[1mheading", true); got != "\x1b[1mheading\x1b[m" {
		t.Fatalf("unclosed style: %q", got)
	}
}
