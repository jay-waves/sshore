//go:build integration && (linux || windows)

package tests_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/files/archivefs"
	"github.com/jay-waves/sshore/internal/files/copyfs"
)

func TestLFRemoteArchiveCopy(t *testing.T) {
	const payload = "file from peer"
	var plain bytes.Buffer
	tw := tar.NewWriter(&plain)
	if err := tw.WriteHeader(&tar.Header{Name: "notes/item.txt", Size: int64(len(payload)), Mode: 0600}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(tw, payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	compress := func(data []byte) []byte {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	var zipped bytes.Buffer
	zw := zip.NewWriter(&zipped)
	entry, err := zw.Create("notes/item.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(entry, payload); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		data   []byte
		nested bool
	}{
		{"data.zip", zipped.Bytes(), true}, {"data.tar", plain.Bytes(), true}, {"data.tar.gz", compress(plain.Bytes()), true}, {"item.txt.gzip", compress([]byte(payload)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, tc.name), tc.data, 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			local, remote := net.Pipe()
			defer local.Close()
			go copyfs.Serve(remote)
			client, err := copyfs.OpenClient(ctx, local)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			root := mountTestRemotePath(dir)
			file, size, err := client.OpenRead(path.Join(root, tc.name))
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			index, err := archivefs.Index(ctx, tc.name, file, size)
			if err != nil {
				t.Fatal(err)
			}
			name := "item.txt"
			if tc.nested {
				name = "notes/" + name
			}
			member, err := index.Member(name)
			if err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(t.TempDir(), "item.txt")
			source, err := member.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer source.Close()
			if err := copyfs.SaveNew(ctx, target, source, member.Size); err != nil {
				t.Fatal(err)
			}
			requireFile(t, target, payload)
			if err := copyfs.SaveNew(ctx, target, strings.NewReader("replacement"), 11); err == nil {
				t.Fatal("overwrote an existing file")
			}
			requireFile(t, target, payload)
		})
	}
}

func TestLFRename(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "source"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "source", "file"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	local, remote := net.Pipe()
	defer local.Close()
	go copyfs.Serve(remote)
	client, err := copyfs.OpenClient(t.Context(), local)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	onPeer := func(name string) string { return mountTestRemotePath(filepath.Join(dir, name)) }
	if err := copyfs.RenameLocal(filepath.Join(dir, "source"), filepath.Join(dir, "local")); err != nil {
		t.Fatal(err)
	}
	if err := client.Rename(onPeer("local"), onPeer("remote")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "occupied"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := client.Rename(onPeer("remote"), onPeer("occupied")); err == nil {
		t.Fatal("renamed onto an existing directory")
	}
	requireFile(t, filepath.Join(dir, "remote", "file"), "original")
}
