//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sftp "github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

type transferStats struct {
	requests, received, sent int64
}

type exportStats map[sshfx.PacketType]transferStats

// Both clients use the export's counters, independent of how writes are framed.
func startExport(t *testing.T, root string, options ...string) (context.Context, io.Reader, io.WriteCloser, func() exportStats) {
	t.Helper()
	server := os.Getenv("SSHO_FS_SERVER")
	if server == "" {
		t.Skip("set SSHO_FS_SERVER to the ssho-export executable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, server, append([]string{root, "--stats"}, options...)...)
	var stats bytes.Buffer
	cmd.Stderr = &stats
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
	wait := sync.OnceFunc(func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("export %v: %s", err, stats.String())
		}
	})
	t.Cleanup(wait)
	return ctx, out, in, func() exportStats {
		wait()
		counts := make(exportStats)
		for line := range strings.Lines(stats.String()) {
			var op int
			var stat transferStats
			if _, err := fmt.Sscanf(line, "sftp op=%d requests=%d received=%d sent=%d",
				&op, &stat.requests, &stat.received, &stat.sent); err == nil {
				counts[sshfx.PacketType(op)] = stat
			}
		}
		if len(counts) == 0 {
			t.Fatalf("missing export counters: %s", stats.String())
		}
		return counts
	}
}

func nativeFileServer(t *testing.T, root string, options ...string) (*sftp.Client, func() exportStats) {
	t.Helper()
	ctx, out, in, stats := startExport(t, root, options...)
	client, err := sftp.NewClientPipe(ctx, out, in)
	if err != nil {
		t.Fatal(err)
	}
	closeClient := sync.OnceFunc(func() { client.Close() })
	t.Cleanup(closeClient)
	return client, func() exportStats {
		closeClient()
		return stats()
	}
}

func runNativeStream(t *testing.T, root, scenario string, options ...string) exportStats {
	t.Helper()
	probe := os.Getenv("SSHO_SFTP_PROBE")
	if probe == "" {
		t.Skip("set SSHO_SFTP_PROBE")
	}
	ctx, out, in, stats := startExport(t, root, options...)
	client := exec.CommandContext(ctx, probe)
	client.Env = append(os.Environ(), "SSHO_MOUNT_SCENARIO="+scenario)
	client.Stdin, client.Stdout, client.Stderr = out, in, os.Stderr
	if err := client.Run(); err != nil {
		t.Fatalf("probe %s: %v", scenario, err)
	}
	return stats()
}

func TestNativeFileServerHandlesSurvivePathReplacement(t *testing.T) {
	root := t.TempDir()
	runNativeStream(t, root, "replace-handles")
	if data, err := os.ReadFile(filepath.Join(root, "数据.txt")); err != nil || string(data) != "replacement" {
		t.Fatalf("replacement %q: %v", data, err)
	}
}

func TestNativeFileServerPathOperations(t *testing.T) {
	root := t.TempDir()
	runNativeStream(t, root, "paths")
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
	runNativeStream(t, t.TempDir(), "create")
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
	runNativeStream(t, root, "parent")
}

func TestNativeFileServerDirectoryEntriesIncludeAttributes(t *testing.T) {
	stats := runNativeStream(t, t.TempDir(), "directory")
	if stats[sshfx.PacketTypeLStat].requests+stats[sshfx.PacketTypeStat].requests != 0 {
		t.Fatal("enumeration repeated metadata lookups")
	}
}

func TestNativeFileServerConcurrentAppend(t *testing.T) {
	runNativeStream(t, t.TempDir(), "append")
}

func TestNativeFileServerOutsideLink(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skip(err)
	}
	runNativeStream(t, root, "outside-link")
}

func TestNativeFileServerVolume(t *testing.T) {
	runNativeStream(t, t.TempDir(), "volume")
}
