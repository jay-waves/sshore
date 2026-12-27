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
	"unsafe"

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
	client, _ := nativeFileServer(t, root)
	remote, err := client.RealPath(".")
	if err != nil || remote != "/" {
		t.Fatalf("resolve native directory: %q, %v", remote, err)
	}
	if stat, err := client.StatVFS(remote); err != nil || stat.Blocks == 0 || stat.BlocksAvail > stat.BlocksFree {
		t.Fatalf("directory capacity: %+v, %v", stat, err)
	}
	document, replacement := "/document.txt", "/replacement.txt"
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
	t.Run("automatic drives mirror the selected root and are released on unmount", func(t *testing.T) {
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
		first := startWindowsMount(t, source, "~", "", true)
		point := filepath.VolumeName(first.destination)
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
		mountedFile := filepath.Join(first.destination, "parent", directory, name)
		if got, err := os.ReadFile(mountedFile); err != nil || string(got) != original {
			t.Fatalf("read mounted file: %q (%v)", got, err)
		}
		second := startWindowsMount(t, source, "~", "", true)
		if got := filepath.VolumeName(second.destination); len(got) != 2 || got[0] >= point[0] || got[1] != ':' {
			t.Fatalf("expected another free drive below %s, got %q", point, got)
		}
		first.stop()
		next := startWindowsMount(t, source, "~", "", true)
		if got := filepath.VolumeName(next.destination) + `\`; got != point {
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

	t.Run("attribute handle survives pool expiry and path reuse", func(t *testing.T) {
		source := t.TempDir()
		before := filepath.Join(source, "before")
		if err := os.WriteFile(before, []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
		point := filepath.Join(t.TempDir(), "mounted")
		mount := startWindowsMount(t, source, "~", point, true)
		name, err := windows.UTF16PtrFromString(filepath.Join(point, "before"))
		if err != nil {
			t.Fatal(err)
		}
		const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
		open := func() windows.Handle {
			t.Helper()
			h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES, share,
				nil, windows.OPEN_EXISTING, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			return h
		}
		h := open()
		file := os.NewFile(uintptr(h), "before")
		defer file.Close()
		if err := windows.CloseHandle(open()); err != nil {
			t.Fatal(err)
		}
		requests := mount.handler
		if requests.opens.Load() != 1 || requests.closes.Load() != 0 {
			t.Fatalf("shared metadata lease: %d opens, %d closes", requests.opens.Load(), requests.closes.Load())
		}
		// A new open after expiry needs a fresh lease, while h keeps the first alive.
		time.Sleep(5500 * time.Millisecond)
		if err := windows.CloseHandle(open()); err != nil {
			t.Fatal(err)
		}
		if requests.opens.Load() != 2 || requests.closes.Load() != 0 {
			t.Fatalf("expired metadata lease: %d opens, %d closes", requests.opens.Load(), requests.closes.Load())
		}
		after := filepath.Join(source, "after")
		if err := os.Rename(before, after); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(before, []byte("replacement"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(after, []byte("updated"), 0600); err != nil {
			t.Fatal(err)
		}
		var info windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(h, &info); err != nil || info.FileSizeLow != 7 {
			t.Fatalf("original file size after rename: %d, %v", info.FileSizeLow, err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(7 * time.Second)
		for requests.closes.Load() < 2 && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		if requests.closes.Load() != 2 {
			t.Fatalf("expected two metadata closes, got %d", requests.closes.Load())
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
	handler     *nativeReadHandler
	stop        func()
}

func startWindowsMount(t *testing.T, source, remote, point string, readOnly bool) *windowsMountFixture {
	t.Helper()
	worker := filepath.Join(filepath.Dir(os.Getenv("SSHO_TEST_WINDOWS_CLIENT")), "ssho-mount.exe")
	// Cleanup closes the owner pipe before cancelling the worker and export.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 45*time.Second)
	t.Cleanup(cancel)
	handler := &nativeReadHandler{home: mountTestRemotePath(source)}
	cmd, wait := nativeMountCommand(t, ctx, worker, remote, point, readOnly, handler)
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
	mount := &windowsMountFixture{destination: point, handler: handler}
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

func TestWindowsMountAttributesAndAllocation(t *testing.T) {
	root := t.TempDir()
	point := startWindowsMount(t, root, "~", "", false).destination
	for _, dir := range []string{root, point} {
		name := filepath.Join(dir, "sample")
		if err := os.WriteFile(name, make([]byte, 16384), 0600); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(name, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		size := int64(4096)
		err = windows.SetFileInformationByHandle(windows.Handle(f.Fd()), windows.FileAllocationInfo, (*byte)(unsafe.Pointer(&size)), 8)
		closeErr := f.Close()
		if err != nil || closeErr != nil {
			t.Fatalf("%s allocation: %v close: %v", dir, err, closeErr)
		}
		for _, mode := range []os.FileMode{0400, 0600} {
			if err := os.Chmod(name, mode); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(filepath.Join(root, "sample"))
			if err != nil || info.Size() != size || info.Mode()&0200 != mode&0200 {
				t.Fatalf("%s backing file: %v %v", dir, info, err)
			}
		}
		if err := os.Remove(name); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWindowsExportBoundaries(t *testing.T) {
	roots := []string{t.TempDir()}
	if base := os.Getenv("SSHO_TEST_UNC_ROOT"); base != "" {
		root, err := os.MkdirTemp(base, "export-")
		if err != nil {
			t.Fatal(err)
		}
		roots = append(roots, root)
		t.Cleanup(func() {
			if err := os.RemoveAll(root); err != nil {
				t.Error(err)
			}
		})
	}
	for _, root := range roots {
		long := strings.Repeat("segment/", 36) + "visible"
		for _, name := range []string{".ssho/private", "n/private", long} {
			path := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("ok"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		// A link to a hidden tree must not bypass first-component filtering.
		if root == roots[0] {
			if err := os.Symlink(filepath.Join(root, "n"), filepath.Join(root, "redirect")); err != nil {
				t.Logf("cannot create reparse point under %s: %v", root, err)
			}
		}
		client, _ := nativeFileServer(t, root, "--exclude-mount-tree")
		if entries, err := client.ReadDir("/"); err != nil || len(entries) != 1 || entries[0].Name() != "segment" {
			t.Fatalf("filtered listing: %v %v", entries, err)
		}
		if data, err := client.ReadFile(long); err != nil || string(data) != "ok" {
			t.Fatalf("%s long path: %q %v", root, data, err)
		}
		names := []string{".ssho", "N", ".SSHO", "n", ".ssho.", "redirect"}
		path, err := windows.UTF16PtrFromString(filepath.Join(root, ".ssho"))
		if err != nil {
			t.Fatal(err)
		}
		var short [1024]uint16
		if n, err := windows.GetShortPathName(path, &short[0], uint32(len(short))); err == nil && n > 0 && int(n) < len(short) {
			names = append(names, filepath.Base(windows.UTF16ToString(short[:n])))
		}
		for _, name := range names {
			if _, err := client.Stat(name + "/private"); err == nil {
				t.Fatalf("visible management alias %s", name)
			}
		}
	}
}
