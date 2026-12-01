//go:build linux && integration

package tests_test

import (
	"archive/zip"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Drive the normal CLI and use a recording system opener so no desktop is needed.
func TestLFArchive(t *testing.T) {
	binary := os.Getenv("SSHORE_TEST_OPENSSH")
	if binary == "" {
		t.Skip("requires a built Linux client")
	}
	root := t.TempDir()
	tools := t.TempDir()
	record := filepath.Join(tools, "opened")
	if err := os.WriteFile(filepath.Join(tools, "xdg-open"), []byte("#!/bin/sh\ncase \"$1\" in *.zip) basename \"$1\";; *) cat \"$1\";; esac >> \"$LF_RECORD\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(root, "sample.zip"))
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(f)
	small, err := z.Create("nested/note.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(small, "opened note\n"); err != nil {
		t.Fatal(err)
	}
	// The large entry only needs central-directory metadata: opening it must hand
	// the original ZIP to the system without trying to read its payload.
	_, err = z.CreateRaw(&zip.FileHeader{Name: "oversized.bin", UncompressedSize64: (128 << 20) + 1})
	if err != nil {
		t.Fatal(err)
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "lf")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "LF_RECORD="+record, "TERM=xterm", "NO_COLOR=1", "PATH="+tools+":"+os.Getenv("PATH"))
	runOpenSSHTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
		wait("sample.zip", true)
		send("jo")
		wait("e Editor", true)
		send("l")
		wait("oversized.bin", true)
		send(":mkdir invalid\r")
		wait("Archive is read-only", true)
		send("jl")
		wait("note.txt", true)
		send("jo")
		wait("o Open", true)
		send("h")
		wait("oversized.bin", true)
		send("jo")
		wait("original ZIP", true)
		wait("o Open", true)
		send("h")
		wait("e Editor", true)
		send("q")
	})
	requireFile(t, record, "sample.zip\nopened note\nsample.zip\n")
}

// Mark a directory and a file, rename the marked file, and paste into another directory.
func TestLFLocalSelection(t *testing.T) {
	binary := os.Getenv("SSHORE_TEST_OPENSSH")
	if binary == "" {
		t.Skip("requires a built Linux client")
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "tree"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"file one", "tree/child", "existing"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("abc"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "lf")
	cmd.Dir = root
	runOpenSSHTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
		wait("\x1b[7m./", true)
		send("/ree\x01t\r")
		wait("\x1b[7mtree/", true)
		send(" ")
		wait("1 selected", true)
		wait("\x1b[7mexisting", true)
		send("\x1bp")
		wait("Mark items with Space first", true)
		send("\x1bk ")
		wait("1 selected", true)
		if err := os.WriteFile(filepath.Join(root, "fresh"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		send("r")
		wait("fresh", true)
		send("/file\r")
		wait("\x1b[7mfile", true)
		send(" ")
		wait("2 selected · 3 B", true)
		wait("\x1b[7mfresh", true)
		send(":mv fi\t")
		wait(`mv "file one" `, true)
		send("existing\r")
		wait("file exists", true)
		send(":mv fi\t")
		wait(`mv "file one" `, true)
		send("\"renamed note\"\r")
		wait("▌renamed note", true)
		send(":mkdir 草稿")
		wait("mkdir 草稿", true)
		send("\x1b")
		wait("p Paste here", true)
		send(":mkdir existing\r")
		wait("file exists", true)
		send(":mkdir \"dest folder\"\r")
		wait("\x1b[7mdest folder/", true)
		send("l")
		wait("\x1b[7m./", true)
		send("p")
		wait("Copied selection", true)
		send("q")
	})
	if _, err := os.Stat(filepath.Join(root, "草稿")); !os.IsNotExist(err) {
		t.Fatalf("cancelled directory creation: stat returned %v", err)
	}
	requireFile(t, filepath.Join(root, "dest folder", "tree", "child"), "abc")
	requireFile(t, filepath.Join(root, "dest folder", "renamed note"), "abc")
	requireFile(t, filepath.Join(root, "existing"), "abc")
}
