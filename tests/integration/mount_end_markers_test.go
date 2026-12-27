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
	// Ordinary v3 needs an extra request to discover the end of a directory.
	pages := runNativeStream(t, root, "v3-list")[fxpReadDir].requests
	stats := runNativeStream(t, root, "markers")
	// The cursor stops after crossing 32 KiB, charging 32 bytes per name.
	// Windows can return a shorter native batch.
	entryBytes := 32 + len("0000-") + 100
	perPage := (32*1024 + entryBytes - 1) / entryBytes
	minPages := int64((count + perPage - 1) / perPage)
	if pages < minPages+1 || stats[fxpReadDir].requests != pages-1 {
		t.Fatalf("READDIR requests with markers %d, without %d", stats[fxpReadDir].requests, pages)
	}
	// Eight 256 KiB blocks, a short append, an empty EOF and a seek back to the head.
	if stats[fxpRead].requests != 11 || stats[fxpWrite].requests != 9 {
		t.Fatalf("unexpected transfer request counts: %v", stats)
	}
}
