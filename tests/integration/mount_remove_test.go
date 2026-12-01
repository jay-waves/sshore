//go:build integration && (linux || windows)

package tests_test

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jay-waves/sshore/internal/files/mountfs"
)

func TestMountRemovesFilesAndEmptyDirectories(t *testing.T) {
	// The nested path also exercises Windows deletion beyond MAX_PATH.
	root := filepath.Join(t.TempDir(), strings.Repeat("a", 130), strings.Repeat("b", 130))
	empty := filepath.Join(root, "empty")
	if err := os.MkdirAll(empty, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "file.txt")
	const content = "preserved after rejected deletions"
	if err := os.WriteFile(file, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	remote := mountTestRemotePath(root)
	client, _ := mountAgentTestClient(t, remote, true, nil)
	remoteFile, remoteDir := path.Join(remote, "file.txt"), path.Join(remote, "empty")

	if err := client.RemoveFile(remoteDir); err == nil {
		t.Fatal("file removal deleted an empty directory")
	}
	if err := client.RemoveDirectory(remoteFile); err == nil {
		t.Fatal("directory removal deleted a regular file")
	}
	if err := client.RemoveDirectory(remote); err == nil {
		t.Fatal("directory removal deleted a nonempty directory")
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != content {
		t.Fatalf("file after rejected deletions: %q, %v", data, err)
	}

	if err := client.RemoveFile(remoteFile); err != nil {
		t.Fatal(err)
	}
	if err := client.RemoveDirectory(remoteDir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{file, empty} {
		if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %q to be gone: %v", name, err)
		}
	}
}

func TestApprovedReadOnlyMountRejectsServerMutation(t *testing.T) {
	root := t.TempDir()
	remote := mountTestRemotePath(root)
	if err := os.WriteFile(filepath.Join(root, "keep"), []byte("contents"), 0600); err != nil {
		t.Fatal(err)
	}
	client, _ := mountAgentTestClient(t, remote, true, &mountfs.Approval{Path: remote, ReadOnly: true})
	// Issue the operation directly so the native mount's read-only flag cannot mask a writable server.
	name := path.Join(remote, "keep")
	if err := client.RemoveFile(name); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("remove: %v", err)
	}
	if info, err := client.Stat(name); err != nil || info.Size() != int64(len("contents")) {
		t.Fatalf("stat after rejection: %v, %v", info, err)
	}
}
