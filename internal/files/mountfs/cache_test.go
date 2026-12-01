package mountfs

import (
	"os"
	"testing"
	"time"

	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

func TestListingSharesOnlyKnownNonLinkAttributes(t *testing.T) {
	var cache ftpMetadataCache
	now := time.Now()
	var entries []os.FileInfo
	for _, tc := range []struct {
		name string
		mode sshfx.FileMode
	}{
		{"file", sshfx.ModeRegular}, {"dir", sshfx.ModeDir},
		{"link", sshfx.ModeSymlink}, {"missing-type", 0},
	} {
		entry := &sshfx.NameEntry{Filename: tc.name}
		entry.Attrs.SetPermissions(tc.mode | 0755)
		entry.Attrs.SetSize(1)
		entry.Attrs.SetACModTime(1, 1)
		entries = append(entries, entry)
	}
	listing := directoryValue("/root", entries)
	listing.key = ftpCacheKey{kind: ftpDirectoryKey, name: "/root"}
	listing.expires = now.Add(ftpDirectoryTTL)
	cache.storeLocked(listing)
	for _, name := range []string{"file", "dir"} {
		key := ftpCacheKey{kind: ftpStatKey, name: "/root/" + name}
		stat := cache.lookupLocked(key)
		key.kind = ftpLstatKey
		if stat == nil || cache.lookupLocked(key) != stat {
			t.Fatalf("%s: path lookups did not share the listing entry", name)
		}
	}
	for _, name := range []string{"link", "missing-type"} {
		key := ftpCacheKey{kind: ftpStatKey, name: "/root/" + name}
		if cache.lookupLocked(key) != nil {
			t.Fatalf("%s: unexpected listing attributes", name)
		}
		// A later STAT may describe a regular target behind a link.
		v := statCacheValue(key.name, entries[0])
		v.key, v.expires = key, now.Add(ftpMetadataTTL)
		cache.storeLocked(v)
		key.kind = ftpLstatKey
		if cache.lookupLocked(key) != nil {
			t.Fatalf("%s: LSTAT reused the target attributes", name)
		}
	}
}
