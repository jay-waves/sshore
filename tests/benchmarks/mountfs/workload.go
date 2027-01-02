// Package mountfs drives the same file operations through FUSE and WinFsp.
package mountfs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
)

const tree = "a/b/c/d/e/文件"

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func Prepare(t *testing.T, root string) {
	t.Helper()
	dir := filepath.Join(root, tree)
	check(t, os.MkdirAll(dir, 0700))
	for i := range 100 {
		check(t, os.WriteFile(filepath.Join(dir, fmt.Sprint(i)), []byte("data"), 0600))
	}
	for _, name := range []string{"original", "locked", "replacement", "shared"} {
		check(t, os.WriteFile(filepath.Join(root, name), []byte(name), 0600))
	}
	check(t, os.Link(filepath.Join(root, "shared"), filepath.Join(root, "alias")))
	locked := filepath.Join(root, "locked")
	check(t, os.Chmod(locked, 0400))
	t.Cleanup(func() { check(t, os.Chmod(locked, 0600)) })
}

func contents(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	check(t, err)
	if string(data) != want {
		t.Fatalf("%s: got %q, want %q", path, data, want)
	}
}

func denied(t *testing.T, path string, flags int) {
	t.Helper()
	f, err := os.OpenFile(path, flags, 0600)
	if err == nil {
		f.Close()
		t.Fatalf("unexpected write access to %s", path)
	}
	if !errors.Is(err, os.ErrPermission) && !errors.Is(err, readOnlyVolume) {
		t.Fatalf("unexpected denial for %s: %v", path, err)
	}
}

func Exercise(t *testing.T, root, source string, ro bool) {
	dir := filepath.Join(root, tree)
	original := filepath.Join(root, "original")
	t.Run("browse", func(t *testing.T) {
		for range 3 {
			items, err := os.ReadDir(dir)
			check(t, err)
			if len(items) != 100 {
				t.Fatalf("got %d entries", len(items))
			}
			for _, item := range items {
				info, err := os.Stat(filepath.Join(dir, item.Name()))
				check(t, err)
				if info.Size() != 4 {
					t.Fatalf("wrong size for %s", item.Name())
				}
			}
		}
	})
	t.Run("permissions", func(t *testing.T) {
		locked := filepath.Join(root, "locked")
		contents(t, locked, "locked")
		if os.Geteuid() != 0 {
			denied(t, locked, os.O_WRONLY)
		}
		if ro {
			denied(t, original, os.O_WRONLY)
			denied(t, filepath.Join(root, "new"), os.O_CREATE|os.O_EXCL|os.O_WRONLY)
			contents(t, filepath.Join(source, "original"), "original")
			if _, err := os.Stat(filepath.Join(source, "new")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("read-only create: %v", err)
			}
		}
	})
	t.Run("parallel-read", func(t *testing.T) {
		for i := range 8 {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				contents(t, filepath.Join(dir, fmt.Sprint(i)), "data")
			})
		}
	})
	if ro {
		return
	}
	t.Run("hardlink", func(t *testing.T) {
		path := filepath.Join(root, "shared")
		f, err := os.Open(path)
		check(t, err)
		defer f.Close()
		before, err := f.Stat()
		check(t, err)
		check(t, os.WriteFile(filepath.Join(root, "alias"), []byte("changed"), 0600))
		after, err := os.Stat(path)
		check(t, err)
		if before.Size() != 6 || after.Size() != 7 {
			t.Fatalf("size through hard link: %d -> %d", before.Size(), after.Size())
		}
		data, err := io.ReadAll(f)
		check(t, err)
		if string(data) != "changed" {
			t.Fatalf("stale read through old fid: %q", data)
		}
	})
	t.Run("directory-reuse", func(t *testing.T) {
		from, to := filepath.Join(root, "before"), filepath.Join(root, "after")
		check(t, os.Mkdir(from, 0700))
		check(t, os.WriteFile(filepath.Join(from, "child"), []byte("old"), 0600))
		_, err := os.ReadDir(from)
		check(t, err)
		check(t, os.Rename(from, to))
		check(t, os.Mkdir(from, 0700))
		if _, err := os.Stat(filepath.Join(from, "child")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("old child visible under reused directory: %v", err)
		}
		contents(t, filepath.Join(to, "child"), "old")
	})
	t.Run("write", func(t *testing.T) {
		path := filepath.Join(root, "new")
		check(t, os.WriteFile(path, []byte("first"), 0600))
		deniedCreate, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			deniedCreate.Close()
		}
		if !errors.Is(err, os.ErrExist) {
			t.Fatalf("exclusive create: %v", err)
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
		check(t, err)
		_, err = f.WriteString(" second")
		check(t, err)
		check(t, f.Sync())
		check(t, f.Close())
		contents(t, path, "first second")
		check(t, os.Truncate(path, 5))
		contents(t, path, "first")
		contents(t, filepath.Join(source, "new"), "first")
	})
	t.Run("replace", func(t *testing.T) {
		f, err := openShared(original)
		check(t, err)
		defer f.Close()
		check(t, os.Rename(original, filepath.Join(root, "moved")))
		check(t, os.WriteFile(original, []byte("temporary"), 0600))
		check(t, os.Rename(filepath.Join(root, "replacement"), original))
		contents(t, original, "replacement")
		contents(t, filepath.Join(source, "moved"), "original")
		contents(t, filepath.Join(source, "original"), "replacement")
		data, err := io.ReadAll(f)
		check(t, err)
		if string(data) != "original" {
			t.Fatalf("old fid read %q", data)
		}
	})
}
