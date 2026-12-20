//go:build integration && (linux || windows)

package tests_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jay-waves/sshore/tests/internal/mountfixture"
)

func TestMountDirectoryWatch(t *testing.T) {
	for _, name := range []string{"plain", "compressed"} {
		t.Run(name, func(t *testing.T) {
			mnt.RunWatch(t, "watch", 1, name == "compressed", nil)
		})
	}
	t.Run("ordinary client does not negotiate notifications", func(t *testing.T) {
		root := t.TempDir()
		client, _ := nativeFileServer(t, root)
		if client.GetExtension("directory-watch@jay-waves.github.io") != "" {
			t.Fatal("unsolicited watch extension")
		}
		if err := os.WriteFile(filepath.Join(root, "item"), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
		if data, err := client.ReadFile("/item"); err != nil || string(data) != "data" {
			t.Fatalf("read %q: %v", data, err)
		}
	})
}
