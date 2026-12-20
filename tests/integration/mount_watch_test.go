//go:build integration && (linux || windows)

package tests_test

import (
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
