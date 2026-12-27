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
	t.Run("ordinary client receives only requested extensions for watches and compression", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "item"), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
		runNativeStream(t, root, "v3-read")
	})
}

// Frame boundaries need not coincide with writes from the export process.
type resetBeforeListing struct {
	io.Writer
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
			if _, err := c.Writer.Write([]byte{0, 0, 0, 9, 210, 0, 0, 0, 0, 0, 0, 0, 0}); err != nil {
				return 0, err
			}
			c.injected = true
		}
		if _, err := c.Writer.Write(c.pending[:size]); err != nil {
			return 0, err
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
