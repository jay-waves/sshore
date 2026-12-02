//go:build linux && integration

package tests_test

import (
	"archive/zip"
	"compress/gzip"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLFOpensLocalFilesAndPreviewsArchives(t *testing.T) {
	binary := os.Getenv("SSHORE_TEST_OPENSSH")
	if binary == "" {
		t.Skip("requires a built Linux client")
	}
	root, tools := t.TempDir(), t.TempDir()
	record := filepath.Join(tools, "opened")
	for name, script := range map[string]string{
		"editor":   "printf 'edited' > \"$1\"\nprintf 'EDITOR_RAN\\n'",
		"pager":    "printf 'PAGER_READ=%s\\n' \"$(cat \"$1\")\"",
		"xdg-open": "printf '%s\\n' \"$1\" >> \"$LF_RECORD\"\ncase \"$1\" in *.zip) printf 'SYSTEM_ZIP\\n';; *) printf 'SYSTEM_READ=%s\\n' \"$(cat \"$1\")\";; esac",
	} {
		if err := os.WriteFile(filepath.Join(tools, name), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "plain.txt"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "raw.bin"), []byte("prefix\x00suffix"), 0600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(root, "sample.zip")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(f)
	member, err := z.Create("docs/note.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(member, "archive text"); err != nil {
		t.Fatal(err)
	}
	// Metadata alone should trigger the fallback before reading the large member.
	if _, err := z.CreateRaw(&zip.FileHeader{Name: "oversized.bin", UncompressedSize64: (128 << 20) + 1}); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	gzipFile, err := os.Create(filepath.Join(root, "single.txt.gz"))
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(gzipFile)
	if _, err := io.WriteString(gz, "gzip text"); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipFile.Close(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "lf")
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"EDITOR="+filepath.Join(tools, "editor"), "PAGER="+filepath.Join(tools, "pager"),
		"LF_RECORD="+record, "TERM=xterm", "NO_COLOR=1", "PATH="+tools+":"+os.Getenv("PATH"))
	runOpenSSHTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
		wait("o Open  i Pager  e Edit", true)
		send("/plain.txt\ri")
		wait("PAGER_READ=original")
		wait("\x1b[7mplain.txt", true)
		send("e")
		wait("EDITOR_RAN")
		wait("\x1b[7mplain.txt", true)
		send("o")
		wait("SYSTEM_READ=edited")
		wait("\x1b[7mplain.txt", true)
		send("/raw.bin\ri")
		wait("File does not look like text", true)
		send("/sample.zip\rl")
		wait("sample.zip!/", true)
		send("/docs\rl")
		wait("sample.zip!/docs", true)
		send("/note.txt\ri")
		wait("PAGER_READ=archive text")
		wait("\x1b[7mnote.txt", true)
		send("e")
		wait("Archive members are read-only", true)
		send("o")
		wait("SYSTEM_READ=archive text")
		wait("\x1b[7mnote.txt", true)
		send("h")
		wait("oversized.bin", true)
		send("/oversized.bin\ro")
		wait("opening the original ZIP")
		wait("SYSTEM_ZIP")
		wait("\x1b[7moversized.bin", true)
		send("h")
		wait("\x1b[7msample.zip", true)
		send("/single.txt.gz\rl")
		wait("single.txt.gz!/", true)
		send("/single.txt\ri")
		wait("PAGER_READ=gzip text")
		wait("\x1b[7msingle.txt", true)
		send("q")
	})
	requireFile(t, filepath.Join(root, "plain.txt"), "edited")
	opened, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	paths := strings.Split(strings.TrimSuffix(string(opened), "\n"), "\n")
	if len(paths) != 3 || paths[0] != filepath.Join(root, "plain.txt") ||
		filepath.Base(paths[1]) != "note.txt" || paths[2] != archive {
		t.Fatalf("system opener received %q", paths)
	}
	if _, err := os.Stat(filepath.Dir(paths[1])); !os.IsNotExist(err) {
		t.Fatalf("archive preview directory remained after quit: %v", err)
	}
}
