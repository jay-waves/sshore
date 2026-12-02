//go:build integration

package tests_test

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/files/mountfs"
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
	if err := mountfs.CheckPlatform(); err != nil {
		t.Fatalf("requires WinFsp: %v", err)
	}

	t.Run("concurrent mounts of the same directory get numbered shares and release their drives", func(t *testing.T) {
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
		connecting := make(chan struct{}, 2)
		connect := make(chan struct{})
		// Both workers choose a candidate before their SFTP connections start.
		barrier := func(ctx context.Context) error {
			connecting <- struct{}{}
			select {
			case <-connect:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		readOnly := startWindowsMount(t, source, "~/parent/"+directory, "", true, barrier)
		writable := startWindowsMount(t, source, "~/parent/"+directory, "", false, barrier)
		for range 2 {
			select {
			case <-connecting:
			case <-time.After(8 * time.Second):
				t.Fatal("workers did not reach the connection barrier")
			}
		}
		close(connect)
		first, second := readOnly.point(t), writable.point(t)
		readonlyFile := filepath.Join(first+`\`, name)
		writableFile := filepath.Join(second+`\`, name)
		firstUNC, secondUNC := finalWindowsMountPath(t, readonlyFile), finalWindowsMountPath(t, writableFile)
		firstShare, secondShare := filepath.VolumeName(firstUNC), filepath.VolumeName(secondUNC)
		if firstShare > secondShare {
			firstShare, secondShare = secondShare, firstShare
		}
		if base := `\\?\UNC\sshore\项目 files`; !strings.EqualFold(firstShare, base) || !strings.EqualFold(secondShare, base+"-2") {
			t.Fatalf("expected the directory name and its numbered share, got %q and %q", firstShare, secondShare)
		}
		if strings.EqualFold(first, second) || strings.EqualFold(firstUNC, secondUNC) {
			t.Fatalf("mounts shared a drive or UNC path: %s and %s", first, second)
		}
		if err := mountfs.ValidateMountpoint(strings.ToLower(first)); err == nil {
			t.Fatalf("accepted occupied drive %s as an explicit mountpoint", first)
		}
		if data, err := os.ReadFile(firstUNC); err != nil || string(data) != original {
			t.Fatalf("read canonical path: %q (%v)", data, err)
		}
		user, err := windows.GetCurrentProcessToken().GetTokenUser()
		if err != nil {
			t.Fatal(err)
		}
		sd, err := windows.GetNamedSecurityInfo(firstUNC, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		// UNC paths resolve outside the drive-letter namespace. Only the mounting
		// account and SYSTEM receive access, even for callers who know the UNC path.
		want, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + user.User.Sid.String() + ")(A;;FA;;;SY)")
		if err != nil {
			t.Fatal(err)
		}
		if sd.String() != want.String() {
			t.Fatalf("UNC permissions %s, want %s", sd, want)
		}
		if file, err := os.OpenFile(firstUNC, os.O_WRONLY, 0); err == nil {
			file.Close()
			t.Fatal("read-only UNC path allowed a write handle")
		}
		const added = "# New through canonical path\n"
		out := filepath.Join(filepath.Dir(secondUNC), "new.md")
		if err := os.WriteFile(out, []byte(added), 0600); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(filepath.Join(root, "new.md")); err != nil || string(data) != added {
			t.Fatalf("write through canonical path: %q (%v)", data, err)
		}
		readOnly.stop()
		if _, err := os.Stat(first + `\`); !os.IsNotExist(err) {
			t.Fatalf("drive %s remained active after unmount: %v", first, err)
		}
		if data, err := os.ReadFile(secondUNC); err != nil || string(data) != original {
			t.Fatalf("second mount after unmounting the first: %q (%v)", data, err)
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
	ready <-chan string
	done  <-chan struct{}
	err   error
	stop  func()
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
			if mount.err != nil {
				t.Errorf("mount stopped with an error: %v", mount.err)
			}
		case <-time.After(12 * time.Second):
			t.Error("mount did not stop")
		}
	})
	t.Cleanup(mount.stop)
	go func() {
		defer close(done)
		mount.err = mountfs.Run(worker, mountfs.Config{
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
					_ = mountfs.Serve(server, version, "fixture", "/"+filepath.ToSlash(source), nil, nil)
				}()
				return client, nil
			},
		}, mountfs.Lifecycle{Ready: func(info mountfs.MountInfo) error {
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

func finalWindowsMountPath(t *testing.T, name string) string {
	t.Helper()
	file, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var buffer [1024]uint16
	// Flags 0 ask for the normalized DOS path used by Windows canonicalization.
	n, err := windows.GetFinalPathNameByHandle(windows.Handle(file.Fd()), &buffer[0], uint32(len(buffer)), 0)
	if err != nil || n >= uint32(len(buffer)) {
		t.Fatalf("resolve final path of %s: length %d, error %v", name, n, err)
	}
	return windows.UTF16ToString(buffer[:n])
}
