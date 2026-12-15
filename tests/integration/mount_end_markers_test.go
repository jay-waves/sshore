//go:build integration && (linux || windows)

package tests_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/mnt"
	sftpbind "github.com/jay-waves/sshore/internal/mnt/sftp"
	sftp "github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

func TestMountCombinedAttributes(t *testing.T) {
	root := t.TempDir()
	local := filepath.Join(root, "data")
	if err := os.WriteFile(local, []byte("abcdef"), 0600); err != nil {
		t.Fatal(err)
	}
	remote := mountTestRemotePath(root)
	client, counts := mountAgentTestClient(t, remote, true, false)
	name := remote + "/data"
	var attrs sshfx.Attributes
	attrs.SetSize(4)
	const stamp = 1700000000
	attrs.SetACModTime(stamp, stamp)
	if err := client.SetStat(t.Context(), name, &attrs); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(local)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 4 || info.ModTime().Unix() != stamp || counts.byType[sshfx.PacketTypeSetStat].Load() != 1 {
		t.Fatalf("combined path update: %v", info)
	}
	f, err := client.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var change sshfx.Attributes
	change.SetSize(2)
	change.SetPermissions(sshfx.FromGoFileMode(0600))
	if err := f.SetStat(t.Context(), &change); err != nil {
		t.Fatal(err)
	}
	info, err = f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 2 || counts.byType[sshfx.PacketTypeFSetStat].Load() != 1 {
		t.Fatalf("combined handle update: %v", info)
	}
}

func TestMountEndMarkers(t *testing.T) {
	root := t.TempDir()
	listing := filepath.Join(root, "listing")
	if err := os.Mkdir(listing, 0700); err != nil {
		t.Fatal(err)
	}
	var expected []string
	for i := range 640 {
		name := fmt.Sprintf("%04d-%s", i, strings.Repeat("x", 100))
		if err := os.WriteFile(filepath.Join(listing, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
		expected = append(expected, name)
	}
	remote := mountTestRemotePath(root)

	var unmarkedPages int64
	for _, markers := range []bool{false, true} {
		name := "ordinary v3"
		if markers {
			name = "negotiated EOF and EOL"
		}
		t.Run(name, func(t *testing.T) {
			const contents, appended = "short document", " with more text"
			localFile := filepath.Join(root, "document.txt")
			if err := os.WriteFile(localFile, []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
			client, counts := mountAgentTestClient(t, remote, markers, false)
			f, err := client.Open(path.Join(remote, "document.txt"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = f.Close() })
			wantReads := int64(2)
			if markers {
				wantReads = 1
			}
			readTail := func(offset int64, want string, requests int64) {
				t.Helper()
				buf := make([]byte, 4096)
				n, err := f.ReadAt(buf, offset)
				if !errors.Is(err, io.EOF) || string(buf[:n]) != want {
					t.Fatalf("read at %d: %q, %v", offset, buf[:n], err)
				}
				if got := counts.byType[sshfx.PacketTypeRead].Swap(0); got != requests {
					t.Fatalf("read at %d used %d requests, want %d", offset, got, requests)
				}
			}
			readTail(0, contents, wantReads)

			// EOF describes one read. A later read on the same handle sees an append.
			writer, err := os.OpenFile(localFile, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, writeErr := writer.WriteString(appended)
			if err := errors.Join(writeErr, writer.Close()); err != nil {
				t.Fatal(err)
			}
			readTail(int64(len(contents)), appended, wantReads)
			readTail(int64(len(contents)+len(appended)), "", 1)
			head := make([]byte, 5)
			if n, err := f.ReadAt(head, 0); n != len(head) || err != nil || string(head) != "short" {
				t.Fatalf("full read after EOF: %d bytes %q, %v", n, head, err)
			}

			dir, err := client.OpenDir(path.Join(remote, "listing"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = dir.Close() })
			first, err := dir.ReadDir(1)
			if err != nil || len(first) != 1 {
				t.Fatalf("first directory entry: %d, %v", len(first), err)
			}
			rest, err := dir.ReadDir(0)
			if err != nil {
				t.Fatal(err)
			}
			names := []string{first[0].Name()}
			for _, entry := range rest {
				names = append(names, entry.Name())
			}
			slices.Sort(names)
			if !slices.Equal(names, expected) {
				t.Fatalf("expected %d fixture entries, got %d entries with differing names", len(expected), len(names))
			}
			pages := counts.byType[sshfx.PacketTypeReadDir].Load()
			if !markers {
				unmarkedPages = pages
				return
			}
			if pages < 2 || pages != unmarkedPages-1 {
				t.Fatalf("negotiated directory used %d requests, ordinary v3 used %d", pages, unmarkedPages)
			}
			if entries, err := dir.ReadDir(1); len(entries) != 0 || !errors.Is(err, io.EOF) {
				t.Fatalf("read after directory EOL: %d, %v", len(entries), err)
			}
			if got := counts.byType[sshfx.PacketTypeReadDir].Load(); got != pages {
				t.Fatal("read after directory EOL sent another request")
			}
		})
	}
}

type mountTestRequests struct {
	io.ReadWriteCloser
	byType    [256]atomic.Int64
	remaining int
}

func (c *mountTestRequests) Write(p []byte) (int, error) {
	// The SFTP wire sends a complete header first, then any separate payload.
	if c.remaining == 0 {
		c.byType[p[4]].Add(1)
		c.remaining = 4 + int(binary.BigEndian.Uint32(p[:4]))
	}
	n, err := c.ReadWriteCloser.Write(p)
	c.remaining -= n
	return n, err
}

func mountTestRemotePath(local string) string {
	remote := filepath.ToSlash(local)
	if runtime.GOOS == "windows" {
		return "/" + remote
	}
	return remote
}

func mountAgentTestClient(t *testing.T, remote string, markers, readOnly bool) (*sftp.Client, *mountTestRequests) {
	t.Helper()
	local, peer := net.Pipe()
	t.Cleanup(func() { _ = local.Close(); _ = peer.Close() })
	deadline := time.Now().Add(20 * time.Second)
	_ = local.SetDeadline(deadline)
	_ = peer.SetDeadline(deadline)

	go func() { _ = sftpbind.Serve(peer, "fixture", remote, nil) }()
	data, _, err := sftpbind.OpenData(local, readOnly, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	return openMountTestSFTP(t, data, deadline, markers)
}

func openMountTestSFTP(t *testing.T, data io.ReadWriteCloser, deadline time.Time, markers bool) (*sftp.Client, *mountTestRequests) {
	t.Helper()
	counts := &mountTestRequests{ReadWriteCloser: data}
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	t.Cleanup(cancel)
	var client *sftp.Client
	var err error
	if markers {
		client, err = sftpbind.OpenClient(ctx, counts, 5*time.Second)
	} else {
		wire := mnt.NewSFTPWire(counts, false)
		client, err = sftp.NewClientPipe(ctx, wire, wire, sftp.WithMaxDataLength(mnt.SFTPDataLength))
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, counts
}
