//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type transferStats struct {
	requests, received, sent int64
}

type exportStats map[int]transferStats

// Mount RPC operations observed by the carrier and exporter counters.
const (
	rpcHello   = 240
	rpcLookup  = 1
	rpcList    = 2
	rpcOpen    = 3
	rpcClose   = 4
	rpcRead    = 5
	rpcWrite   = 6
	rpcSetAttr = 7
)

func runNativeStream(t *testing.T, root, scenario string, options ...string) exportStats {
	t.Helper()
	probe, server := os.Getenv("SSHO_MOUNT_PROBE"), os.Getenv("SSHO_FS_SERVER")
	if probe == "" || server == "" {
		t.Skip("set SSHO_MOUNT_PROBE and SSHO_FS_SERVER")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, server, append([]string{root, "--stats"}, options...)...)
	var stats bytes.Buffer
	cmd.Stderr = &stats
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	probe, err = filepath.Abs(probe)
	if err != nil {
		t.Fatal(err)
	}
	client := exec.CommandContext(ctx, probe)
	client.Env = append(os.Environ(), "SSHO_MOUNT_SCENARIO="+scenario)
	client.Stdout, client.Stderr = in, os.Stderr
	if scenario == "watch" || scenario == "watch-reset" {
		client.Dir = root
	}
	out, err := client.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	cmd.Stdout = out
	var carrier *resetBeforeListing
	if scenario == "watch-reset" {
		carrier = &resetBeforeListing{Writer: out}
		cmd.Stdout = carrier
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	err = client.Run()
	in.Close()
	if serverErr := cmd.Wait(); err != nil || serverErr != nil {
		t.Fatalf("probe %s: %v, export %v: %s", scenario, err, serverErr, stats.String())
	}
	if carrier != nil && !carrier.pipelined {
		t.Fatal("missing pipelined WATCH and LOOKUP")
	}
	counts := make(exportStats)
	for line := range strings.Lines(stats.String()) {
		var op int
		var stat transferStats
		if _, err := fmt.Sscanf(line, "rpc op=%d requests=%d received=%d sent=%d",
			&op, &stat.requests, &stat.received, &stat.sent); err == nil {
			counts[op] = stat
		}
	}
	if len(counts) == 0 {
		t.Fatalf("missing export counters: %s", stats.String())
	}
	return counts
}

func TestNativeFileServerRPC(t *testing.T) {
	root := t.TempDir()
	// Exceed the 256 KiB page even with short metadata records.
	for i := range 2048 {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("%0110d", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	counts := runNativeStream(t, root, "rpc-files")
	if counts[rpcList].requests != 1 || counts[rpcRead].requests != 8 || counts[rpcWrite].requests != 8 {
		t.Fatalf("unexpected RPC counts: %v", counts)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 2048 {
		t.Fatalf("unexpected export entry count: %d, %v", len(entries), err)
	}
}

func TestNativeFileServerHandles(t *testing.T) {
	root := t.TempDir()
	for name, data := range map[string]string{"before": "old", "replacement": "fresh"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	runNativeStream(t, root, "handles")
	if data, err := os.ReadFile(filepath.Join(root, "数据.txt")); err != nil || string(data) != "replacement" {
		t.Fatalf("replacement %q: %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "before")); err != nil || string(data) != "fresh" {
		t.Fatalf("replacement content: %q, %v", data, err)
	}
	info, err := os.Stat(filepath.Join(root, "after"))
	if err != nil || info.ModTime().Unix() != 1700000100 {
		t.Fatalf("moved file metadata: %v, %v", info, err)
	}
}

func TestNativeFileServerPathOperations(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "outside"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	// Resolve the replaced file and check root, stat and four canonical lookups.
	if stats := runNativeStream(t, root, "paths"); stats[rpcLookup].requests != 6 {
		t.Fatalf("unexpected path lookup count: %v", stats)
	}
	if data, err := os.ReadFile(filepath.Join(root, "sub", "target")); err != nil || string(data) != "sou" {
		t.Fatalf("replacement: %q, %v", data, err)
	}
	t.Run("reject links inside the export", func(t *testing.T) {
		if err := os.Symlink("sub", filepath.Join(root, "alias")); err != nil {
			t.Skipf("cannot create directory link: %v", err)
		}
		runNativeStream(t, root, "resolve-link")
	})
}

func TestNativeFileServerReadOnly(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	runNativeStream(t, root, "rpc-read-only", "--read-only")
}

func TestNativeFileServerDirectoryEntriesIncludeAttributes(t *testing.T) {
	stats := runNativeStream(t, t.TempDir(), "directory")
	if stats[rpcLookup].requests != 1 || stats[rpcList].requests != 1 {
		t.Fatal("enumeration repeated metadata lookups")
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
	runNativeStream(t, root, "outside-link")
}

func TestNativeFileServerTransfer(t *testing.T) {
	stats := runNativeStream(t, t.TempDir(), "transfer")
	if stats[rpcList].requests != 1 {
		t.Fatalf("expected one streamed LIST: %v", stats)
	}
	// Eight 256 KiB blocks, a short append, an empty EOF and a seek back to the head.
	if stats[rpcRead].requests != 11 || stats[rpcWrite].requests != 9 {
		t.Fatalf("unexpected transfer request counts: %v", stats)
	}
	read, written := stats[rpcRead].sent, stats[rpcWrite].received
	if read <= 0 || written <= 0 || read >= 1<<20 || written >= 1<<20 {
		t.Fatalf("expected compressed DATA and WRITE packets: %v", stats)
	}
}
