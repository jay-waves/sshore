//go:build integration

package tests_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp/v2/localfs"
	"golang.org/x/sys/windows"
)

func TestWindowsMountFileOperations(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const oldData, newData = "old document", "replacement"
	for name, data := range map[string]string{"document.txt": oldData, "replacement.txt": newData} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	client, _ := plainPathTestClient(t, &localfs.ServerHandler{}, true)
	remote, info, err := client.RealPathWithStat(root)
	if err != nil || remote != mountTestRemotePath(root) || !info.IsDir() {
		t.Fatalf("resolve native directory: %q, %v, %v", remote, info, err)
	}
	if stat, err := client.StatVFS(remote); err != nil || stat.Blocks == 0 || stat.BlocksAvail > stat.BlocksFree {
		t.Fatalf("directory capacity: %+v, %v", stat, err)
	}
	document, replacement := remote+"/document.txt", remote+"/replacement.txt"
	old, err := client.Open(document)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if err := client.Rename(replacement, document); err != nil {
		t.Fatal(err)
	}
	if data, err := io.ReadAll(old); err != nil || string(data) != oldData {
		t.Fatalf("original open handle: %q, %v", data, err)
	}
	if data, err := client.ReadFile(document); err != nil || string(data) != newData {
		t.Fatalf("replaced document: %q, %v", data, err)
	}
}

// Check what Windows reports, independently of SFTP write enforcement.
func checkVolumeFlags(t *testing.T, point string, readOnly bool) {
	t.Helper()
	root, err := windows.UTF16PtrFromString(filepath.VolumeName(point) + `\`)
	if err != nil {
		t.Fatal(err)
	}
	var flags uint32
	if err := windows.GetVolumeInformation(root, nil, 0, nil, nil, &flags, nil, 0); err != nil {
		t.Fatal(err)
	}
	const required = windows.FILE_CASE_SENSITIVE_SEARCH | windows.FILE_CASE_PRESERVED_NAMES |
		windows.FILE_UNICODE_ON_DISK | windows.FILE_PERSISTENT_ACLS
	if flags&required != required || (flags&windows.FILE_READ_ONLY_VOLUME != 0) != readOnly {
		t.Fatalf("volume %s flags %#x, read-only requested %t", point, flags, readOnly)
	}
}

func TestWindowsMount(t *testing.T) {
	t.Run("automatic drives expose the remote root and are released on unmount", func(t *testing.T) {
		source := t.TempDir()
		const directory = "项目 Files"
		root := filepath.Join(source, "parent", directory)
		if err := os.MkdirAll(root, 0700); err != nil {
			t.Fatal(err)
		}
		const name = "文档 with spaces.md"
		const original = "# Mounted document\n"
		if err := os.WriteFile(filepath.Join(root, name), []byte(original), 0600); err != nil {
			t.Fatal(err)
		}
		first := startWindowsMount(t, source, "/", "", true)
		point := first.destination
		checkVolumeFlags(t, point, true)
		if len(point) != 2 || point[1] != ':' {
			t.Fatalf("expected a Windows drive letter, got %q", point)
		}
		point += `\`
		volume := filepath.VolumeName(root)
		drive := strings.ToLower(strings.TrimSuffix(volume, ":"))
		entries, err := os.ReadDir(point)
		if err != nil || !slices.ContainsFunc(entries, func(entry os.DirEntry) bool {
			return entry.Name() == drive && entry.IsDir()
		}) {
			t.Fatalf("drive %s in directory mirror: %v, %v", drive, entries, err)
		}
		mountedFile := filepath.Join(point, drive, strings.TrimPrefix(root, volume), name)
		if got, err := os.ReadFile(mountedFile); err != nil || string(got) != original {
			t.Fatalf("read mounted file: %q (%v)", got, err)
		}
		second := startWindowsMount(t, source, "/", "", true)
		if got := second.destination; len(got) != 2 || got[0] >= point[0] || got[1] != ':' {
			t.Fatalf("expected another free drive below %s, got %q", point, got)
		}
		first.stop()
		next := startWindowsMount(t, source, "/", "", true)
		if got := next.destination + `\`; got != point {
			t.Fatalf("released drive %q was not reused, got %q", point, got)
		}
	})

	t.Run("subtree mounts keep the drive path and hide siblings", func(t *testing.T) {
		source := t.TempDir()
		root := filepath.Join(source, "project")
		if err := os.Mkdir(root, 0700); err != nil {
			t.Fatal(err)
		}
		for _, file := range []string{filepath.Join(root, "inside"), filepath.Join(source, "outside")} {
			if err := os.WriteFile(file, []byte("data"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		mount := startWindowsMount(t, source, mountTestRemotePath(root), "", false)
		point := mount.destination
		checkVolumeFlags(t, point, false)
		root, err := filepath.EvalSymlinks(root)
		if err != nil {
			t.Fatal(err)
		}
		volume := filepath.VolumeName(root)
		want := filepath.Join(filepath.VolumeName(point)+"/", strings.ToLower(strings.TrimSuffix(volume, ":")), strings.TrimPrefix(root, volume))
		if !strings.EqualFold(point, want) {
			t.Fatalf("mounted at %q, want %q", point, want)
		}
		if got, err := os.ReadFile(filepath.Join(point, "inside")); err != nil || string(got) != "data" {
			t.Fatalf("read selected directory: %q, %v", got, err)
		}
		parent := filepath.Dir(point)
		entries, err := os.ReadDir(parent)
		if err != nil || len(entries) != 1 || entries[0].Name() != "project" {
			t.Fatalf("parent entries: %v, %v", entries, err)
		}
		if _, err := os.Stat(filepath.Join(parent, "outside")); !os.IsNotExist(err) {
			t.Fatalf("sibling lookup: %v", err)
		}
		if err := os.Mkdir(filepath.Join(parent, "new"), 0700); err == nil {
			t.Fatal("created a sibling")
		}
	})

	t.Run("edits on a writable drive reach the selected remote subtree", func(t *testing.T) {
		source := t.TempDir()
		mount := startWindowsMount(t, source, "~", "", false)
		point := mount.destination
		draft := filepath.Join(point, "draft")
		if err := os.WriteFile(draft, []byte("version 1"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(draft, 7); err != nil {
			t.Fatal(err)
		}
		final := filepath.Join(point, "文档.txt")
		if err := os.Rename(draft, final); err != nil {
			t.Fatal(err)
		}
		remote := filepath.Join(source, "文档.txt")
		if data, err := os.ReadFile(remote); err != nil || string(data) != "version" {
			t.Fatalf("remote content %q: %v", data, err)
		}
		if err := os.Remove(final); err != nil {
			t.Fatal(err)
		}
		mount.stop()
		if entries, err := os.ReadDir(source); err != nil || len(entries) != 0 {
			t.Fatalf("remote entries after delete: %v, %v", entries, err)
		}
	})

	t.Run("a shared handle follows a rename and keeps its file identity", func(t *testing.T) {
		source := t.TempDir()
		if err := os.WriteFile(filepath.Join(source, "before"), []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
		point := startWindowsMount(t, source, "~", "", false).destination
		before, after := filepath.Join(point, "before"), filepath.Join(point, "after")
		name, err := windows.UTF16PtrFromString(before)
		if err != nil {
			t.Fatal(err)
		}
		const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
		h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, share,
			nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		f := os.NewFile(uintptr(h), before)
		defer f.Close()
		if err := os.Rename(before, after); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(before, []byte("other"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte("new"), 0); err != nil {
			t.Fatal(err)
		}
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
		for file, want := range map[string]string{"before": "other", "after": "new"} {
			if got, err := os.ReadFile(filepath.Join(source, file)); err != nil || string(got) != want {
				t.Fatalf("%s contains %q, want %q: %v", file, got, want, err)
			}
		}
	})

	t.Run("large listings preserve Unicode names across batches", func(t *testing.T) {
		source := t.TempDir()
		want := make([]string, 513)
		for i := range want {
			want[i] = fmt.Sprintf("文档-%04d-🗂.txt", i)
			if err := os.WriteFile(filepath.Join(source, want[i]), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		point := startWindowsMount(t, source, "~", "", true).destination
		entries, err := os.ReadDir(point)
		if err != nil || len(entries) != len(want) {
			t.Fatalf("listing returned %d entries, %v", len(entries), err)
		}
		for i, entry := range entries {
			if entry.Name() != want[i] {
				t.Fatalf("entry %d is %q, want %q", i, entry.Name(), want[i])
			}
		}
	})

	t.Run("concurrent reads from one handle preserve independent offsets", func(t *testing.T) {
		source := t.TempDir()
		const block = 128 << 10
		data := make([]byte, 8*block)
		for i := range data {
			data[i] = byte(i/block + 1)
		}
		if err := os.WriteFile(filepath.Join(source, "data"), data, 0600); err != nil {
			t.Fatal(err)
		}
		point := startWindowsMount(t, source, "~", "", true).destination
		f, err := os.Open(filepath.Join(point, "data"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		var readers sync.WaitGroup
		for i := range 8 {
			readers.Go(func() {
				buf := make([]byte, block)
				if _, err := f.ReadAt(buf, int64(i*block)); err != nil || !bytes.Equal(buf, data[i*block:(i+1)*block]) {
					t.Errorf("read block %d: %v", i, err)
				}
			})
		}
		readers.Wait()
	})

	t.Run("directory mounts can be read and remove their junction on unmount", func(t *testing.T) {
		source := t.TempDir()
		const name = "source.txt"
		if err := os.WriteFile(filepath.Join(source, name), []byte("directory mount"), 0600); err != nil {
			t.Fatal(err)
		}
		point := filepath.Join(t.TempDir(), "mounted")
		mount := startWindowsMount(t, source, "~", point, true)
		if data, err := os.ReadFile(filepath.Join(mount.destination, name)); err != nil || string(data) != "directory mount" {
			t.Fatalf("read through directory mount: %q (%v)", data, err)
		}
		mount.stop()
		if _, err := os.Lstat(point); !os.IsNotExist(err) {
			t.Fatalf("junction remained after unmount: %v", err)
		}
	})
}

type windowsMountFixture struct {
	destination string
	stop        func()
}

func startWindowsMount(t *testing.T, source, remote, point string, readOnly bool) *windowsMountFixture {
	t.Helper()
	worker := filepath.Join(filepath.Dir(os.Getenv("SSHO_TEST_WINDOWS_CLIENT")), "ssho-mount.exe")
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	t.Cleanup(cancel)
	handler := &nativeReadHandler{home: mountTestRemotePath(source)}
	cmd, wait := nativeMountCommand(t, ctx, worker, remote, point, readOnly, handler)
	cmd.Args = append(cmd.Args, "--windows-paths")
	cmd.Stderr = os.Stderr
	control, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	mount := &windowsMountFixture{destination: point}
	mount.stop = sync.OnceFunc(func() {
		control.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("mount worker: %v", err)
		}
		if err := wait(); err != nil {
			t.Errorf("SFTP peer: %v", err)
		}
	})
	t.Cleanup(mount.stop)
	if _, err := io.WriteString(control, "test\nmount\n"); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(output)
	if !lines.Scan() || !strings.HasPrefix(lines.Text(), "prepare ") ||
		!lines.Scan() || !lines.Scan() || !lines.Scan() {
		t.Fatalf("mount stopped before readiness: %v", lines.Err())
	}
	if point == "" {
		destination, ok := strings.CutPrefix(lines.Text(), "ready ")
		if !ok || destination == "" {
			t.Fatalf("missing drive: %q", lines.Text())
		}
		mount.destination = strings.TrimSuffix(destination, `\`)
	} else if lines.Text() != "ready" {
		t.Fatalf("unexpected mount response: %q", lines.Text())
	}
	return mount
}
