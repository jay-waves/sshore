//go:build integration && (linux || windows)

package tests_test

import (
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestMountDirectoryWatch(t *testing.T) {
	t.Run("native client", func(t *testing.T) {
		runWatch(t, "watch")
	})
	t.Run("client can omit watches and compression", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "item"), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
		runNativeStream(t, root, "rpc-read-only", "--read-only")
	})
}

// Frame boundaries need not coincide with writes from the export process.
type resetBeforeListing struct {
	io.Writer
	pending   []byte
	injected  bool
	ack       []byte
	pipelined bool
}

func (c *resetBeforeListing) Write(p []byte) (int, error) {
	c.pending = append(c.pending, p...)
	for len(c.pending) >= 4 {
		size := 4 + int(binary.BigEndian.Uint32(c.pending))
		if len(c.pending) < size {
			break
		}
		// Hold the first WATCH status until LOOKUP has already completed.
		// A client that waits for the ACK before sending LOOKUP will time out.
		if !c.pipelined && c.ack == nil && size == 13 && c.pending[4] == 101 {
			c.ack = append([]byte(nil), c.pending[:size]...)
			c.pending = c.pending[size:]
			continue
		}
		if !c.injected && size >= 13 && (c.pending[4] == 241 || c.pending[4] == 242) {
			// Empty directory_change denotes notification overflow.
			if _, err := c.Writer.Write([]byte{0, 0, 0, 9, 210, 0, 0, 0, 0, 0, 0, 0, 0}); err != nil {
				return 0, err
			}
			c.injected = true
		}
		if _, err := c.Writer.Write(c.pending[:size]); err != nil {
			return 0, err
		}
		if c.ack != nil && c.pending[4] == 105 {
			if _, err := c.Writer.Write(c.ack); err != nil {
				return 0, err
			}
			c.ack = nil
			c.pipelined = true
		}
		c.pending = c.pending[size:]
	}
	return len(p), nil
}

func TestMountWatchResetDuringListing(t *testing.T) {
	runWatch(t, "watch-reset")
}

func runWatch(t *testing.T, scenario string) {
	t.Helper()
	root := t.TempDir()
	for name, data := range map[string][]byte{"bulk": make([]byte, 2<<20), "item": nil} {
		if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	runNativeStream(t, root, scenario, "--read-only")
}
