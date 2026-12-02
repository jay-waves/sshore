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

func TestLFBrowserServiceOnlyListsAndReadsArchives(t *testing.T) {
	root := t.TempDir()
	archivePath := filepath.Join(root, "example.zip")
	if err := os.WriteFile(archivePath, []byte("archive bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "plain.txt"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	local, remote := net.Pipe()
	defer remote.Close()
	defer local.Close()
	if err := local.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	go func() { _ = copyfs.ServeBrowser(remote) }()
	client, err := sftp.NewClientPipe(t.Context(), local, local)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	dir := mountTestRemotePath(root)
	entries, err := client.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("list: %v (%v)", entries, err)
	}
	archive, info, err := client.OpenWithStat(path.Join(dir, "example.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	data, err := io.ReadAll(archive)
	if err != nil || string(data) != "archive bytes" || info.Size() != int64(len(data)) {
		t.Fatalf("archive: %q (%v)", data, err)
	}
	if f, err := client.Open(path.Join(dir, "plain.txt")); err == nil {
		f.Close()
		t.Fatal("browser opened an ordinary file")
	}
	if f, err := client.Create(path.Join(dir, "new.zip")); err == nil {
		f.Close()
		t.Fatal("browser created an archive")
	}
	if err := client.Mkdir(path.Join(dir, "new-dir"), 0700); err == nil {
		t.Fatal("browser created a directory")
	}
}
