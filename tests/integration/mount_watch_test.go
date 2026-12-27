//go:build integration && (linux || windows)

package tests_test

import (
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/jay-waves/sshore/tests/internal/mountfixture"
)

func TestMountDirectoryWatch(t *testing.T) {
	t.Run("native client", func(t *testing.T) {
		mountfixture.RunWatch(t, "watch", 1, nil)
	})
	t.Run("ordinary client receives only requested extensions for watches and compression", func(t *testing.T) {
		root := t.TempDir()
		client, _ := nativeFileServer(t, root)
		for _, name := range []string{"directory-watch@jay-waves.github.io", "snappy@jay-waves.github.io"} {
			if client.GetExtension(name) != "" {
				t.Fatalf("unsolicited extension %s", name)
			}
		}
		if err := os.WriteFile(filepath.Join(root, "item"), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
		if data, err := client.ReadFile("/item"); err != nil || string(data) != "data" {
			t.Fatalf("read %q: %v", data, err)
		}
	})
}

// Frame boundaries need not coincide with writes from the export process.
type resetBeforeListing struct {
	net.Conn
	pending  []byte
	injected bool
}

func (c *resetBeforeListing) Write(p []byte) (int, error) {
	c.pending = append(c.pending, p...)
	for len(c.pending) >= 4 {
		size := 4 + int(binary.BigEndian.Uint32(c.pending))
		if len(c.pending) < size {
			break
		}
		if !c.injected && size >= 13 && c.pending[4] == 104 && binary.BigEndian.Uint32(c.pending[9:]) > 1 { // Skip single-name REALPATH replies.
			// Empty directory_change denotes notification overflow.
			if _, err := c.Conn.Write([]byte{0, 0, 0, 9, 210, 0, 0, 0, 0, 0, 0, 0, 0}); err != nil {
				return 0, err
			}
			c.injected = true
		}
		if _, err := c.Conn.Write(c.pending[:size]); err != nil {
			return 0, err
		}
		c.pending = c.pending[size:]
	}
	return len(p), nil
}

func TestMountWatchResetDuringListing(t *testing.T) {
	mountfixture.RunWatch(t, "watch-reset", 1, func(c net.Conn) net.Conn { return &resetBeforeListing{Conn: c} })
}
