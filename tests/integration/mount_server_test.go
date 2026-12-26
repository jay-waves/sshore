//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	sftp "github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

func nativeFileServer(t *testing.T, root string, options ...string) (*sftp.Client, *mountTestRequests) {
	t.Helper()
	server := os.Getenv("SSHO_FS_SERVER")
	if server == "" {
		t.Skip("set SSHO_FS_SERVER to the ssho-export executable")
	}
	// Keep the process alive until the client closes stdin during cleanup.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, server, append([]string{root}, options...)...)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	})
	requests := &mountTestRequests{ReadWriteCloser: struct {
		io.Reader
		io.WriteCloser
	}{out, in}}
	client, err := sftp.NewClientPipe(ctx, out, requests)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return client, requests
}

func TestNativeFileServerHandlesSurvivePathReplacement(t *testing.T) {
	root := t.TempDir()
	client, _ := nativeFileServer(t, root)
	const name = "数据.txt"
	path := filepath.Join(root, name)
	writer, err := client.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.WriteAt([]byte("abcdef"), 0); err != nil {
		t.Fatal(err)
	}
	reader, err := client.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	// Reusing a name must not redirect metadata, writes or truncation.
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.WriteAt([]byte("XY"), 1); err != nil {
		t.Fatal(err)
	}
	if err := writer.Truncate(3); err != nil {
		t.Fatal(err)
	}
	if err := writer.Sync(); err != nil {
		t.Fatal(err)
	}
	if info, err := reader.Stat(); err != nil || info.Size() != 3 {
		t.Fatalf("handle stat: %v %v", info, err)
	}
	buf := make([]byte, 3)
	if _, err := reader.ReadAt(buf, 0); err != nil || string(buf) != "aXY" {
		t.Fatalf("read %q: %v", buf, err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "replacement" {
		t.Fatalf("replacement %q: %v", data, err)
	}
}

func TestNativeFileServerPathOperations(t *testing.T) {
	root := t.TempDir()
	client, _ := nativeFileServer(t, root)
	if info, err := client.LStat("/"); err != nil || !info.IsDir() {
		t.Fatalf("mount root: %v, %v", info, err)
	}
	if err := client.Mkdir("/sub", 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"source", "target"} {
		if err := os.WriteFile(filepath.Join(root, "sub", name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.Truncate("/sub/source", 3); err != nil {
		t.Fatal(err)
	}
	if err := client.Rename("/sub/source", "/sub/target"); err != nil {
		t.Fatal(err)
	}
	path, err := client.RealPath("./sub/target")
	if err != nil {
		t.Fatal(err)
	}
	info, err := client.Stat(path)
	if err != nil || path != "/sub/target" || info.Size() != 3 {
		t.Fatalf("resolved target: %q, %v, %v", path, info, err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "sub", "target")); err != nil || string(data) != "sou" {
		t.Fatalf("replacement: %q, %v", data, err)
	}
}

func TestNativeFileServerReadOnly(t *testing.T) {
	root := t.TempDir()
	client, _ := nativeFileServer(t, root, "--read-only")
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	if client.Mkdir("sub", 0700) == nil || client.Truncate("file", 0) == nil ||
		client.Rename("file", "renamed") == nil || !errors.Is(client.Remove("file"), os.ErrPermission) {
		t.Fatal("read-only server allowed a path mutation")
	}
	if _, err := client.OpenFile("file", os.O_WRONLY|os.O_TRUNC, 0); err == nil {
		t.Fatal("read-only server opened writer")
	}
	f, err := client.Open("file")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(0); err == nil {
		t.Fatal("read handle accepted truncate")
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestNativeFileServerCreatePreservesExistingHandle(t *testing.T) {
	root := t.TempDir()
	client, _ := nativeFileServer(t, root)
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := client.Open("file")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := client.OpenFile("file", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600); err == nil {
		t.Fatal("exclusive create replaced an existing file")
	}
	w, err := client.Create("file")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if info, err := f.Stat(); err != nil || info.Size() != 0 {
		t.Fatalf("original handle should see truncation: %v %v", info, err)
	}
}

func TestNativeFileServerRejectsParentLookup(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "outside"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	client, _ := nativeFileServer(t, root)
	if _, err := client.Open("../outside"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("parent lookup: %v", err)
	}
}

func TestNativeFileServerDirectoryEntriesIncludeAttributes(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "数据"), []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	client, requests := nativeFileServer(t, root)
	items, err := client.ReadDir("/")
	if err != nil || len(items) != 2 {
		t.Fatalf("root entries %v: %v", items, err)
	}
	info, err := items[1].Info()
	if err != nil || !items[0].IsDir() || info.Name() != "数据" || info.Size() != 3 {
		t.Fatalf("directory attributes %v: %v", info, err)
	}
	if requests.byType[sshfx.PacketTypeLStat].Load()+requests.byType[sshfx.PacketTypeStat].Load() != 0 {
		t.Fatal("enumeration repeated metadata lookups")
	}
}

func TestNativeFileServerConcurrentAppend(t *testing.T) {
	root := t.TempDir()
	client, _ := nativeFileServer(t, root)
	var wg sync.WaitGroup
	for _, b := range []byte("AB") {
		f, err := client.OpenFile("log", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			defer f.Close()
			for range 64 {
				if _, err := f.Write(bytes.Repeat([]byte{b}, 128)); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	data, err := os.ReadFile(filepath.Join(root, "log"))
	if err != nil || len(data) != 2*64*128 {
		t.Fatalf("appended %d bytes: %v", len(data), err)
	}
	counts := map[byte]int{}
	for len(data) > 0 {
		if !bytes.Equal(data[:128], bytes.Repeat(data[:1], 128)) {
			t.Fatal("torn append")
		}
		counts[data[0]]++
		data = data[128:]
	}
	if counts['A'] != 64 || counts['B'] != 64 {
		t.Fatal(counts)
	}
}

func TestNativeFileServerOutsideLink(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skip(err)
	}
	client, _ := nativeFileServer(t, root)
	if f, err := client.Open("link/secret"); err == nil {
		f.Close()
		t.Fatal("opened file outside export")
	}
}
