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

	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/files/dirlist"
	"github.com/jay-waves/sshore/internal/termui"
)

type archiveScreen func(string)

func (f archiveScreen) Write(p []byte) (int, error) { f(string(p)); return len(p), nil }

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
			input := make(chan termui.KeyInput, 4)
			step := 0
			opts := termui.LFOptions{Dir: root, OpenArchive: client.OpenArchive, Join: func(d, n string) string { return path.Join(d, n) }, Parent: path.Dir,
				ReadDir: func(ctx context.Context, name string) ([]dirlist.Entry, error) {
					return dirlist.FromDirEntries(client.ReadDir(ctx, name))
				}, Input: input,
				Output: archiveScreen(func(frame string) {
					switch {
					case step == 0 && strings.Contains(frame, "│ "+tc.name+" "):
						input <- termui.KeyInput{Data: []byte("jl")}
						step++
					case step == 1 && tc.nested && strings.Contains(frame, "│ notes/ "):
						input <- termui.KeyInput{Data: []byte("jl")}
						step++
					case step >= 1 && step <= 2 && strings.Contains(frame, "│ item.txt ") && (!tc.nested || step == 2):
						input <- termui.KeyInput{Data: []byte("jc")}
						step = 3
					}
				})}
			selection, err := new(termui.LocalConsole).Browse(ctx, opts, true)
			if err != nil {
				t.Fatal(err)
			}
			if selection.Member == nil {
				t.Fatalf("selected ordinary path %q", selection.Path)
			}
			defer selection.CloseArchive()
			target := filepath.Join(t.TempDir(), "item.txt")
			source, err := selection.Member.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer source.Close()
			if err := copyfs.SaveNew(ctx, target, source, selection.Member.Size); err != nil {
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
