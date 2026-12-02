//go:build integration && (linux || windows)

package tests_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/files/copyfs"
	sftp "github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
	"github.com/pkg/sftp/v2/localfs"
)

func TestApprovedDirectoryUploadStaysInDestination(t *testing.T) {
	parent := t.TempDir()
	sibling := filepath.Join(parent, "sibling")
	if err := os.Mkdir(sibling, 0700); err != nil {
		t.Fatal(err)
	}
	chosen := filepath.Join(parent, "chosen")
	if err := os.Mkdir(chosen, 0700); err != nil {
		t.Fatal(err)
	}
	backend, err := copyfs.NewDirectoryServer(chosen, true)
	if err != nil {
		t.Fatal(err)
	}
	local, remote := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer backend.Close()
		_ = backend.Serve(remote)
	}()
	t.Cleanup(func() {
		_ = local.Close()
		_ = remote.Close()
		<-done
	})
	if err := local.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	client, err := copyfs.OpenClient(t.Context(), local)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.Mkdir("/../sibling/new", 0755); err == nil {
		t.Fatal("the opened destination granted access to its sibling")
	}
	if err := client.Mkdir("/sibling", 0755); err != nil {
		t.Fatal(err)
	}
	if err := client.UploadReader(strings.NewReader("tree payload"), "/sibling/file", 12, nil); err != nil {
		t.Fatal(err)
	}
	requireFile(t, filepath.Join(parent, "chosen", "sibling", "file"), "tree payload")
	if runtime.GOOS == "linux" {
		if err := os.Symlink("../sibling", filepath.Join(parent, "chosen", "escape")); err != nil {
			t.Fatal(err)
		}
		if err := client.Mkdir("/escape/new", 0755); err == nil {
			t.Fatal("a symbolic link granted access to the destination's sibling")
		}
	}
	if entries, err := os.ReadDir(sibling); err != nil || len(entries) != 0 {
		t.Fatalf("sibling changed: %v (%v)", entries, err)
	}
}

func TestDirectCopyKeepsFileOpenWhileListing(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "source"), []byte("copy me"), 0600); err != nil {
		t.Fatal(err)
	}
	local, remote := net.Pipe()
	t.Cleanup(func() { _ = local.Close(); _ = remote.Close() })
	deadline := time.Now().Add(5 * time.Second)
	_ = local.SetDeadline(deadline)
	go func() { _ = copyfs.Serve(remote) }()
	client, counts := openMountTestSFTP(t, local, deadline, false)
	dir := mountTestRemotePath(root)
	file, info, err := client.OpenWithStat(path.Join(dir, "source"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if info.Name() != "source" || info.Size() != 7 || !info.Mode().IsRegular() {
		t.Fatalf("open attributes: %v", info)
	}
	requireOpenRequests(t, counts, 1, 0, 0)
	entries, err := client.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "source" {
		t.Fatalf("listing: %v, %v", entries, err)
	}
	data, err := io.ReadAll(file)
	if err != nil || string(data) != "copy me" {
		t.Fatalf("open source after listing: %q, %v", data, err)
	}
}

func requireOpenRequests(t *testing.T, counts *mountTestRequests, ext, open, fstat int64) {
	t.Helper()
	got := [3]int64{
		counts.byType[sshfx.PacketTypeExtended].Load(),
		counts.byType[sshfx.PacketTypeOpen].Load(),
		counts.byType[sshfx.PacketTypeFStat].Load(),
	}
	if want := [3]int64{ext, open, fstat}; got != want {
		t.Fatalf("EXTENDED, OPEN, FSTAT counts %v, want %v", got, want)
	}
}

func TestCopyOpenWithStat(t *testing.T) {
	name := filepath.Join(t.TempDir(), "note")
	if err := os.WriteFile(name, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	remote := mountTestRemotePath(name)
	t.Run("ordinary server receives OPEN and FSTAT", func(t *testing.T) {
		client, counts := plainServerTestClient(t, &sftp.Server{Handler: &localfs.ServerHandler{}})
		file, info, err := client.OpenWithStat(remote)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if info.Size() != 3 || info.Name() != "note" {
			t.Fatal(info)
		}
		requireOpenRequests(t, counts, 0, 1, 1)
	})
	t.Run("custom open policy sees the ordinary request", func(t *testing.T) {
		server := &sftp.Server{Handler: &localfs.ServerHandler{}, EnableOpenStat: true}
		err := sftp.Hijack(server, func(context.Context, *sshfx.OpenPacket) error { return sshfx.StatusPermissionDenied })
		if err != nil {
			t.Fatal(err)
		}
		client, counts := plainServerTestClient(t, server)
		if _, _, err := client.OpenWithStat(remote); !errors.Is(err, fs.ErrPermission) {
			t.Fatal(err)
		}
		requireOpenRequests(t, counts, 0, 1, 0)
	})
	for _, tc := range []struct {
		name    string
		enabled bool
	}{{"extended stat failure closes on server", true}, {"ordinary stat failure closes from client", false}} {
		t.Run(tc.name, func(t *testing.T) {
			closed := make(chan struct{})
			server := &sftp.Server{Handler: &denyHandleStat{closed: closed}, EnableOpenStat: tc.enabled}
			client, counts := plainServerTestClient(t, server)
			f, info, err := client.OpenWithStat(remote)
			if !errors.Is(err, fs.ErrPermission) || f != nil || info != nil {
				t.Fatalf("failed open: %v %v %v", f, info, err)
			}
			select {
			case <-closed:
			default:
				t.Fatal("failed stat left its file open")
			}
			if tc.enabled {
				requireOpenRequests(t, counts, 1, 0, 0)
			} else {
				requireOpenRequests(t, counts, 0, 1, 1)
			}
		})
	}
}

type denyHandleStat struct {
	localfs.ServerHandler
	closed chan struct{}
}

func (s *denyHandleStat) Open(ctx context.Context, req *sshfx.OpenPacket) (sftp.FileHandler, error) {
	file, err := s.ServerHandler.Open(ctx, req)
	if err != nil {
		return nil, err
	}
	return &statDeniedFile{file, s.closed}, nil
}

type statDeniedFile struct {
	sftp.FileHandler
	closed chan struct{}
}

func (*statDeniedFile) Stat() (*sshfx.Attributes, error) { return nil, sshfx.StatusPermissionDenied }
func (f *statDeniedFile) Close() error                   { err := f.FileHandler.Close(); close(f.closed); return err }
