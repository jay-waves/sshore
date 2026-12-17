//go:build integration

package tests_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sftp "github.com/jay-waves/sshore/tests/internal/mountfixture"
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
	client, _ := mountAgentTestClient(t, mountTestRemotePath(root), true, false)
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
	if err := sftp.CheckPlatform(); err != nil {
		t.Fatalf("load bundled WinFsp: %v", err)
	}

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
		first := startWindowsMount(t, source, "/", "", true, nil)
		point := first.point(t)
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
		second := startWindowsMount(t, source, "/", "", true, nil)
		if got := second.point(t); len(got) != 2 || got[0] >= point[0] || got[1] != ':' {
			t.Fatalf("expected another free drive below %s, got %q", point, got)
		}
		first.stop()
		next := startWindowsMount(t, source, "/", "", true, nil)
		if got := next.point(t) + `\`; got != point {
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
		mount := startWindowsMount(t, source, mountTestRemotePath(root), "", false, nil)
		point := mount.point(t)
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
		mount := startWindowsMount(t, source, "~", "", false, nil)
		point := mount.point(t)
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
		point := startWindowsMount(t, source, "~", "", false, nil).point(t)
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
		point := startWindowsMount(t, source, "~", "", true, nil).point(t)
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
		point := startWindowsMount(t, source, "~", "", true, nil).point(t)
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
		mount := startWindowsMount(t, source, "~", point, true, nil)
		if data, err := os.ReadFile(filepath.Join(mount.point(t), name)); err != nil || string(data) != "directory mount" {
			t.Fatalf("read through directory mount: %q (%v)", data, err)
		}
		mount.stop()
		if _, err := os.Lstat(point); !os.IsNotExist(err) {
			t.Fatalf("junction remained after unmount: %v", err)
		}
	})
}

type windowsMountFixture struct {
	ready         <-chan string
	done          <-chan struct{}
	err           error
	expectFailure bool
	stop          func()
}

func startWindowsMount(t *testing.T, source, remote, point string, readOnly bool, barrier func(context.Context) error) *windowsMountFixture {
	t.Helper()
	worker, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	ready := make(chan string, 1)
	mount := &windowsMountFixture{ready: ready, done: done}
	mount.stop = sync.OnceFunc(func() {
		cancel()
		select {
		case <-done:
			if mount.err != nil && !mount.expectFailure {
				t.Errorf("mount stopped with an error: %v", mount.err)
			}
		case <-time.After(12 * time.Second):
			t.Error("mount did not stop")
		}
	})
	t.Cleanup(mount.stop)
	go func() {
		defer close(done)
		mount.err = sftp.Run(worker, sftp.Config{
			Mountpoint: point, Remote: remote,
			ReadOnly: readOnly, StartupTimeout: 10 * time.Second, IOTimeout: 5 * time.Second,
			Open: func(ctx context.Context) (io.ReadWriteCloser, error) {
				if barrier != nil {
					if err := barrier(ctx); err != nil {
						return nil, err
					}
				}
				client, server := net.Pipe()
				go func() {
					_ = sftp.Serve(server, "fixture", "/"+filepath.ToSlash(source), nil)
				}()
				return client, nil
			},
		}, sftp.Lifecycle{Ready: func(info sftp.MountInfo) error {
			ready <- info.Mountpoint
			return nil
		}})
	}()
	return mount
}

func (mount *windowsMountFixture) point(t *testing.T) string {
	t.Helper()
	select {
	case point := <-mount.ready:
		return point
	case <-mount.done:
		t.Fatalf("mount failed before readiness: %v", mount.err)
	case <-time.After(12 * time.Second):
		t.Fatal("mount did not become ready")
	}
	return ""
}
