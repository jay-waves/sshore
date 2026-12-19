//go:build integration && (linux || windows)

package tests_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jay-waves/sshore/tests/internal/mountfixture"
	sftp "github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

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
	// Ordinary v3 needs an extra request to discover the end of a directory.
	client, counts := nativeFileServer(t, root)
	entries, err := client.ReadDir("/listing")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	if !slices.Equal(names, expected) {
		t.Fatal("ordinary v3 listing differs from fixture")
	}
	pages := counts.byType[sshfx.PacketTypeReadDir].Load()
	stats := runNativeStream(t, root, "markers")
	if pages < 3 || stats[sshfx.PacketTypeReadDir] != pages-1 {
		t.Fatalf("READDIR requests with markers %d, without %d", stats[sshfx.PacketTypeReadDir], pages)
	}
	// Eight 256 KiB blocks, a short append, an empty EOF and a seek back to the head.
	if stats[sshfx.PacketTypeRead] != 11 || stats[sshfx.PacketTypeWrite] != 9 {
		t.Fatalf("unexpected transfer request counts: %v", stats)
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

func openMountTestSFTP(t *testing.T, data io.ReadWriteCloser, deadline time.Time) (*sftp.Client, *mountTestRequests) {
	t.Helper()
	counts := &mountTestRequests{ReadWriteCloser: data}
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	t.Cleanup(cancel)
	wire := mnt.NewSFTPWire(counts, false)
	opts := []sftp.ClientOption{sftp.WithMaxDataLength(mnt.SFTPDataLength)}
	client, err := sftp.NewClientPipe(ctx, wire, wire, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, counts
}
