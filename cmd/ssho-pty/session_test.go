package main

import (
	"testing"

	"github.com/jay-waves/sshore/internal/sys"
)

func TestLaunchEnvironment(t *testing.T) {
	t.Setenv("SSHO_WORKER_KEYS", "private")
	t.Setenv("SSHORE_ID", "old")
	t.Setenv("SSH_CONNECTION", "connection")
	t.Setenv("TERM", "old")
	t.Setenv("SHELL", "sh")
	l := launch{term: "xterm", id: "new"}
	if err := l.prepare("echo"); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"SSHO_WORKER_KEYS": "", "SSHORE_ID": "", "SSH_CONNECTION": "", "TERM": "xterm", "SSHO_ID": "new"} {
		if got := sys.EnvValue(l.Env, k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

func TestWorkerRequests(t *testing.T) {
	l := launch{args: []string{"", "a'b"}}
	if got := l.command("echo", sys.QuotePOSIX); got != `echo '' 'a'\''b'` {
		t.Fatal(got)
	}
	for _, d := range []Size{{Cols: 0, Rows: 1}, {Cols: 65535, Rows: 1}, {Cols: 1, Rows: 32768}} {
		if terminalSize(int(d.Cols), int(d.Rows)).Cols != 0 {
			t.Fatal("invalid dimensions accepted", d)
		}
	}
}
