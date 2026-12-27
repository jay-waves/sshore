//go:build integration && (linux || windows)

package tests_test

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMountRealPathStat(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "target"), []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	counts := runNativeStream(t, root, "resolve")
	// Root resolution plus four explicit lookups.
	if counts[rpcLookup].requests != 5 {
		t.Fatalf("expected one realpath-stat per lookup: %v", counts)
	}
	t.Run("reject links inside the export", func(t *testing.T) {
		if err := os.Symlink("sub", filepath.Join(root, "alias")); err != nil {
			t.Skipf("cannot create directory link: %v", err)
		}
		runNativeStream(t, root, "resolve-link")
	})
}
