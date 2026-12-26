package main

import (
	"os"
	"path/filepath"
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
	dir := t.TempDir()
	hosted := launch{hosted: filepath.Join(dir, "ssho")}
	if err := hosted.prepare("echo"); err != nil {
		t.Fatal(err)
	}
	if sys.EnvValue(hosted.Env, "SSH_CONNECTION") != "connection" || sys.EnvValue(hosted.Env, "PATH") != dir+string(os.PathListSeparator)+os.Getenv("PATH") {
		t.Fatal("hosted launch lost connection or executable path")
	}
}

func TestWorkerRequests(t *testing.T) {
	var l launch
	if l.setting("PATH", "bad") || l.setting("SSHO_ARG", "a\x00b") {
		t.Fatal("accepted invalid setting")
	}
	for _, arg := range []string{"", "a'b"} {
		if !l.setting("SSHO_ARG", arg) {
			t.Fatal("rejected argument")
		}
	}
	if got := l.command("echo", sys.QuotePOSIX); got != `echo '' 'a'\''b'` {
		t.Fatal(got)
	}
	for _, d := range []dimensions{{Cols: 0, Rows: 1}, {Cols: 65537, Rows: 1}, {Cols: 1, Rows: 32768}} {
		if d.size().Cols != 0 {
			t.Fatal("invalid dimensions accepted", d)
		}
	}
}
