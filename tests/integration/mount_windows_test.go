//go:build integration

package tests_test

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/mnt/sftp"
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
	client, _ := mountAgentTestClient(t, mountTestRemotePath(root), true, nil)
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

func TestWindowsMount(t *testing.T) {
	if err := sftp.CheckPlatform(); err != nil {
		t.Fatalf("requires WinFsp: %v", err)
	}

	t.Run("a hostname mirrors the drive list and releases its directory on unmount", func(t *testing.T) {
		t.Setenv("USERPROFILE", t.TempDir())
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
		second := startWindowsMount(t, source, "/", "", false, nil)
		second.expectFailure = true
		select {
		case <-second.done:
			if second.err == nil {
				t.Fatal("second mount unexpectedly claimed the same hostname path")
			}
		case <-time.After(12 * time.Second):
			t.Fatal("conflicting mount did not fail")
		}
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		wantPrefix := filepath.Join(home, "mnt", "windows-mount")
		if !strings.EqualFold(point, wantPrefix) {
			t.Fatalf("mountpoint = %q, want %q", point, wantPrefix)
		}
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
		first.stop()
		if _, err := os.Lstat(wantPrefix); !os.IsNotExist(err) {
			t.Fatalf("hostname directory remained after unmount: %v", err)
		}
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
	const version = "0.0.0"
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
			Mountpoint: point, Remote: remote, Version: version, Name: "windows-mount",
			ReadOnly: readOnly, StartupTimeout: 10 * time.Second, IOTimeout: 5 * time.Second,
			Open: func(ctx context.Context) (io.ReadWriteCloser, error) {
				if barrier != nil {
					if err := barrier(ctx); err != nil {
						return nil, err
					}
				}
				client, server := net.Pipe()
				go func() {
					_ = sftp.Serve(server, version, false, "fixture", "/"+filepath.ToSlash(source), nil, nil)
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
