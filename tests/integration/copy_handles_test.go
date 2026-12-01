//go:build integration && (linux || windows)

package tests_test

import (
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/files/copyfs"
	sftp "github.com/pkg/sftp/v2"
)

func TestDirectCopyKeepsFileOpenWhileListing(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "source"), []byte("copy me"), 0600); err != nil {
		t.Fatal(err)
	}
	local, remote := net.Pipe()
	t.Cleanup(func() { _ = local.Close(); _ = remote.Close() })
	_ = local.SetDeadline(time.Now().Add(5 * time.Second))
	go func() { _ = copyfs.Serve(remote) }()
	client, err := sftp.NewClientPipe(t.Context(), local, local)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	dir := mountTestRemotePath(root)
	file, err := client.Open(path.Join(dir, "source"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	entries, err := client.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "source" {
		t.Fatalf("listing: %v, %v", entries, err)
	}
	data, err := io.ReadAll(file)
	if err != nil || string(data) != "copy me" {
		t.Fatalf("open source after listing: %q, %v", data, err)
	}
}
