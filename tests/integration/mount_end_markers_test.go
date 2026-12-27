//go:build integration && (linux || windows)

package tests_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
	pages := counts()[sshfx.PacketTypeReadDir].requests
	stats := runNativeStream(t, root, "markers")
	// The cursor stops after crossing 32 KiB, charging 32 bytes per name.
	// Windows can return a shorter native batch.
	entryBytes := 32 + len(expected[0])
	perPage := (32*1024 + entryBytes - 1) / entryBytes
	minPages := int64((len(expected) + perPage - 1) / perPage)
	if pages < minPages+1 || stats[sshfx.PacketTypeReadDir].requests != pages-1 {
		t.Fatalf("READDIR requests with markers %d, without %d", stats[sshfx.PacketTypeReadDir].requests, pages)
	}
	// Eight 256 KiB blocks, a short append, an empty EOF and a seek back to the head.
	if stats[sshfx.PacketTypeRead].requests != 11 || stats[sshfx.PacketTypeWrite].requests != 9 {
		t.Fatalf("unexpected transfer request counts: %v", stats)
	}
}
