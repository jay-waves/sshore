//go:build integration

package tests_test

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestWindowsCopyID(t *testing.T) {
	if os.Getenv("SSHO_TEST_WINDOWS_CLIENT") == "" {
		t.Skip("requires the elevated Windows system test runner")
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "ssh"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSHO_TEST_DATA_ROOT", root)
	script, err := filepath.Abs(filepath.Join("internal", "ssh", "copy_id.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSHO_TEST_INSTALL_SCRIPT", script)
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	pub := ssh.MarshalAuthorizedKey(key)
	cmd := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", `$env:ProgramData=$env:SSHO_TEST_DATA_ROOT; $shared=$true; $expected='e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855'; $key=[Console]::ReadLine(); & ([ScriptBlock]::Create([IO.File]::ReadAllText($env:SSHO_TEST_INSTALL_SCRIPT)))`)
	cmd.Stdin = strings.NewReader(strings.TrimSpace(string(pub)) + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install into isolated shared store: %v: %s", err, out)
	}
	file := filepath.Join(root, "ssh", "administrators_authorized_keys")
	got, err := os.ReadFile(file)
	if err != nil || strings.TrimSpace(string(got)) != strings.TrimSpace(string(pub)) {
		t.Fatalf("shared store: %q, %v", got, err)
	}
	t.Setenv("SSHO_TEST_KEY_FILE", file)
	cmd = exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", `$ErrorActionPreference='Stop'; $a=[IO.File]::GetAccessControl($env:SSHO_TEST_KEY_FILE); if (!$a.AreAccessRulesProtected) {throw $a.Sddl}; $a.GetAccessRules($true,$true,[Security.Principal.SecurityIdentifier]) | ForEach-Object {$_.IdentityReference.Value} | Sort-Object`)
	acl, err := cmd.CombinedOutput()
	if err != nil || strings.Join(strings.Fields(string(acl)), ",") != "S-1-5-18,S-1-5-32-544" {
		t.Fatalf("shared store ACL: %q, %v", acl, err)
	}
	t.Run("copy-id tolerates a reader and waits for a writer to finish", func(t *testing.T) {
		reader, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		writer, err := os.OpenFile(file, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()

		cmd := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", `$env:ProgramData=$env:SSHO_TEST_DATA_ROOT; $shared=$true; [Console]::WriteLine('ready'); & ([ScriptBlock]::Create([IO.File]::ReadAllText($env:SSHO_TEST_INSTALL_SCRIPT)))`)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer cmd.Process.Kill()
		output := bufio.NewReader(stdout)
		ready, err := output.ReadString('\n')
		if err != nil || strings.TrimSpace(ready) != "ready" {
			t.Fatalf("start snapshot: %q, %v", ready, err)
		}
		// Keep the writer open through the first attempt. The reader stays
		// open for the entire operation, including the successful retry.
		time.Sleep(time.Second)
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		snapshot, err := io.ReadAll(output)
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(snapshot)) != base64.StdEncoding.EncodeToString(got) {
			t.Fatalf("unexpected snapshot: %q", snapshot)
		}
	})
}
