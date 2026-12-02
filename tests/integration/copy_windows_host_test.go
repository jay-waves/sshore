//go:build integration && (linux || windows)

package tests_test

import (
	"context"
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func windowsFixtureSSH(t *testing.T) (string, []string) {
	t.Helper()
	key, hosts := os.Getenv("SSHORE_TEST_WINDOWS_SSH_KEY"), os.Getenv("SSHORE_TEST_WINDOWS_SSH_HOSTS")
	if key == "" || hosts == "" {
		if runtime.GOOS == "windows" && os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatal("Windows OpenSSH fixture was not configured")
		}
		t.Skip("requires the Windows OpenSSH fixture or a configured SSHORE_TEST_WINDOWS_HOST for copy")
	}
	return key, []string{"-F", "none", "-p", "22222", "-l", "sshore-fixture", "-i", key,
		"-o", "IdentitiesOnly=yes", "-o", "UserKnownHostsFile=" + hosts, "-o", "StrictHostKeyChecking=yes"}
}

func TestCopyWindowsOpenSSH(t *testing.T) {
	host := os.Getenv("SSHORE_TEST_WINDOWS_HOST")
	var route []string
	if host == "" {
		host = "127.0.0.1"
		_, opts := windowsFixtureSSH(t)
		route = append([]string{"--ssh"}, opts...)
	}
	binary := os.Getenv("SSHORE_TEST_WINDOWS_CLIENT")
	if binary == "" {
		t.Fatal("set SSHORE_TEST_WINDOWS_CLIENT to the native client executable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	dir := t.TempDir()
	copyFile := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, binary, append(append([]string{"cp"}, args...), route...)...)
		cmd.Dir = dir
		return cmd.CombinedOutput()
	}
	remoteProgram := func(ctx context.Context, program ...string) *exec.Cmd {
		args := append([]string{"go", host}, route...)
		return exec.CommandContext(ctx, binary, append(append(args, "--"), program...)...)
	}

	name := "sshore copy " + rand.Text() + ".bin"
	remote := host + ":~/" + name
	payload := strings.Repeat("Windows OpenSSH\x00\xff\r\n", 4096)
	source := filepath.Join(dir, "source")
	if err := os.WriteFile(source, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := copyFile("source", remote); err != nil {
		t.Fatalf("upload: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if out, err := remoteProgram(cleanup, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			`[IO.File]::Delete((Join-Path $HOME '`+name+`'))`).CombinedOutput(); err != nil {
			t.Errorf("remove fixture file: %v\n%s", err, out)
		}
	})
	home, err := remoteProgram(ctx, "cmd.exe", "/d", "/c", "echo", "%USERPROFILE%").Output()
	if err != nil {
		t.Fatal(err)
	}
	absolute := host + ":" + strings.ReplaceAll(strings.TrimSpace(string(home)), `\`, "/") + "/" + name
	if out, err := copyFile(absolute, "download"); err != nil {
		t.Fatalf("download by drive path: %v\n%s", err, out)
	}
	requireFile(t, filepath.Join(dir, "download"), payload)

	if err := os.WriteFile(source, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := copyFile("source", remote); err == nil || !strings.Contains(string(out), "destination already exists") {
		t.Fatalf("upload over existing file: %v\n%s", err, out)
	}
	if out, err := copyFile("--no-compress", remote, "after-refusal"); err != nil {
		t.Fatalf("read after refused overwrite: %v\n%s", err, out)
	}
	requireFile(t, filepath.Join(dir, "after-refusal"), payload)
}
