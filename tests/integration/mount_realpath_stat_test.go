//go:build integration && (linux || windows)

package tests_test

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	sftp "github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
	"github.com/pkg/sftp/v2/localfs"
)

func TestMountRealPathStat(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	remote := mountTestRemotePath(root)
	const contents = "hello"
	if err := os.WriteFile(filepath.Join(root, "note.txt"), []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}

	t.Run("mount agent returns the canonical path and type in one request", func(t *testing.T) {
		client, counts := plainPathTestClient(t, &localfs.ServerHandler{}, true)
		resolved, info, err := client.RealPathWithStat(remote)
		if err != nil || resolved != remote || !info.IsDir() {
			t.Fatalf("resolve directory: %q, %v, %v", resolved, info, err)
		}
		requireResolveRequests(t, counts, 1, 0, 0)

		resolved, info, err = client.RealPathWithStat(path.Join(remote, "note.txt"))
		if err != nil || resolved != path.Join(remote, "note.txt") ||
			!info.Mode().IsRegular() || info.Size() != int64(len(contents)) {
			t.Fatalf("resolve file: %q, %v, %v", resolved, info, err)
		}
		requireResolveRequests(t, counts, 1, 0, 0)

		if _, _, err := client.RealPathWithStat(path.Join(remote, "missing")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("resolve missing path: %v", err)
		}
		requireResolveRequests(t, counts, 1, 0, 0)

		if resolved, err := client.RealPath(remote); err != nil || resolved != remote {
			t.Fatalf("ordinary REALPATH: %q, %v", resolved, err)
		}
		requireResolveRequests(t, counts, 0, 1, 0)

		t.Run("attributes describe the symlink target", func(t *testing.T) {
			target := filepath.Join(root, "target")
			if err := os.Mkdir(target, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(root, "alias")); err != nil {
				if runtime.GOOS == "windows" {
					t.Skipf("creating a symlink on this Windows host: %v", err)
				}
				t.Fatal(err)
			}
			resolved, info, err := client.RealPathWithStat(path.Join(remote, "alias"))
			if err != nil || resolved != path.Join(remote, "target") || !info.IsDir() {
				t.Fatalf("resolve symlink: %q, %v, %v", resolved, info, err)
			}
			requireResolveRequests(t, counts, 1, 0, 0)
		})
	})

	t.Run("server without the extension receives REALPATH and STAT", func(t *testing.T) {
		client, counts := plainPathTestClient(t, &localfs.ServerHandler{}, false)
		resolved, info, err := client.RealPathWithStat(remote)
		if err != nil || resolved != remote || !info.IsDir() {
			t.Fatalf("resolve using ordinary v3: %q, %v, %v", resolved, info, err)
		}
		requireResolveRequests(t, counts, 0, 1, 1)
	})

	t.Run("server denial during STAT returns in one response", func(t *testing.T) {
		client, counts := plainPathTestClient(t, &deniedPathStat{}, true)
		if _, _, err := client.RealPathWithStat(remote); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("resolve denied path: %v", err)
		}
		requireResolveRequests(t, counts, 1, 0, 0)
	})
}

func requireResolveRequests(t *testing.T, counts *mountTestRequests, extended, realpath, stat int64) {
	t.Helper()
	got := [3]int64{
		counts.byType[sshfx.PacketTypeExtended].Swap(0),
		counts.byType[sshfx.PacketTypeRealPath].Swap(0),
		counts.byType[sshfx.PacketTypeStat].Swap(0),
	}
	if want := [3]int64{extended, realpath, stat}; got != want {
		t.Fatalf("EXTENDED, REALPATH, STAT request counts %v, want %v", got, want)
	}
}

type deniedPathStat struct{ localfs.ServerHandler }

func (*deniedPathStat) Stat(_ context.Context, req *sshfx.StatPacket) (*sshfx.Attributes, error) {
	return nil, &fs.PathError{Op: "stat", Path: req.Path, Err: syscall.EACCES}
}

func plainPathTestClient(t *testing.T, handler sftp.ServerHandler, realPathStat bool) (*sftp.Client, *mountTestRequests) {
	t.Helper()
	return plainServerTestClient(t, &sftp.Server{Handler: handler, EnableRealPathStat: realPathStat})
}

func plainServerTestClient(t *testing.T, server *sftp.Server) (*sftp.Client, *mountTestRequests) {
	t.Helper()
	local, peer := net.Pipe()
	t.Cleanup(func() { _ = local.Close(); _ = peer.Close() })
	deadline := time.Now().Add(5 * time.Second)
	_ = local.SetDeadline(deadline)
	_ = peer.SetDeadline(deadline)
	go func() { _ = server.Serve(peer) }()
	return openMountTestSFTP(t, local, deadline)
}
