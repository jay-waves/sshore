//go:build integration && (linux || windows)

package tests_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMountEndMarkers(t *testing.T) {
	root := t.TempDir()
	listing := filepath.Join(root, "listing")
	if err := os.Mkdir(listing, 0700); err != nil {
		t.Fatal(err)
	}
	const count = 640
	for i := range count {
		name := fmt.Sprintf("%04d-%s", i, strings.Repeat("x", 100))
		if err := os.WriteFile(filepath.Join(listing, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	stats := runNativeStream(t, root, "markers")
	if stats[rpcList].requests != 1 {
		t.Fatalf("expected one streamed LIST: %v", stats)
	}
	// Eight 256 KiB blocks, a short append, an empty EOF and a seek back to the head.
	if stats[rpcRead].requests != 11 || stats[rpcWrite].requests != 9 {
		t.Fatalf("unexpected transfer request counts: %v", stats)
	}
}
