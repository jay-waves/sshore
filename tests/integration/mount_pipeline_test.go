//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/mnt"
	sftp "github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
	"github.com/pkg/sftp/v2/localfs"
)

func TestMountReadPipeline(t *testing.T) {
	root := t.TempDir()
	name := filepath.Join(root, "document")
	data := make([]byte, 20*mnt.SFTPDataLength+23)
	for i := range data {
		data[i] = byte(i / mnt.SFTPDataLength)
	}
	if err := os.WriteFile(name, data, 0600); err != nil {
		t.Fatal(err)
	}
	remote := mountTestRemotePath(name)
	t.Run("one open returns handle attributes and parallel blocks preserve offsets", func(t *testing.T) {
		client, counts := mountAgentTestClient(t, mountTestRemotePath(root), true, false)
		file, info, err := client.OpenWithStat(remote)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if info.Size() != int64(len(data)) || counts.byType[sshfx.PacketTypeExtended].Load() != 1 ||
			counts.byType[sshfx.PacketTypeFStat].Load() != 0 {
			t.Fatal("expected handle and size in the open reply")
		}
		got := make([]byte, len(data))
		if _, err := file.ReadAt(got, 0); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("read across block boundaries: %v", err)
		}
	})
	t.Run("a slow first block does not hold up a later read", func(t *testing.T) {
		handler := &overlapHandler{later: make(chan struct{})}
		client, _ := plainServerTestClient(t, &sftp.Server{
			Handler: handler, ParallelReads: true, MaxDataLength: mnt.SFTPDataLength,
		})
		file, _, err := client.OpenWithStat(remote)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		got := make([]byte, 2*mnt.SFTPDataLength)
		if _, err := file.ReadAt(got, 0); err != nil || !bytes.Equal(got, data[:len(got)]) {
			t.Fatalf("overlapping reads: %v", err)
		}
	})
}

type overlapHandler struct {
	localfs.ServerHandler
	later chan struct{}
}

func (h *overlapHandler) Open(ctx context.Context, req *sshfx.OpenPacket) (sftp.FileHandler, error) {
	file, err := h.ServerHandler.Open(ctx, req)
	if err != nil {
		return nil, err
	}
	return &overlapFile{FileHandler: file, later: h.later}, nil
}

type overlapFile struct {
	once sync.Once
	sftp.FileHandler
	later chan struct{}
}

func (f *overlapFile) ReadAt(b []byte, off int64) (int, error) {
	// Release the first read only when the second has reached the filesystem.
	if off == 0 {
		select {
		case <-f.later:
		case <-time.After(2 * time.Second):
			return 0, os.ErrDeadlineExceeded
		}
	} else {
		f.once.Do(func() { close(f.later) })
	}
	return f.FileHandler.ReadAt(b, off)
}
