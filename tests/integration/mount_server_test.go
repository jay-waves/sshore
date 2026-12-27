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

// SFTP v3 request codes observed by the fault injector and export counters.
const (
	fxpInit     = 1
	fxpOpen     = 3
	fxpClose    = 4
	fxpRead     = 5
	fxpWrite    = 6
	fxpLStat    = 7
	fxpFStat    = 8
	fxpSetStat  = 9
	fxpFSetStat = 10
	fxpReadDir  = 12
	fxpRealPath = 16
	fxpStat     = 17
	fxpExtended = 200
)

func runNativeStream(t *testing.T, root, scenario string, options ...string) exportStats {
	t.Helper()
	probe, server := os.Getenv("SSHO_SFTP_PROBE"), os.Getenv("SSHO_FS_SERVER")
	if probe == "" || server == "" {
		t.Skip("set SSHO_SFTP_PROBE and SSHO_FS_SERVER")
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
	if scenario == "watch-reset" {
		cmd.Stdout = &resetBeforeListing{Writer: out}
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	err = client.Run()
	in.Close()
	if serverErr := cmd.Wait(); err != nil || serverErr != nil {
		t.Fatalf("probe %s: %v, export %v: %s", scenario, err, serverErr, stats.String())
	}
	counts := make(exportStats)
	prefix := "sftp"
	if strings.HasPrefix(scenario, "rpc-") {
		prefix = "rpc"
	}
	for line := range strings.Lines(stats.String()) {
		var op int
		var stat transferStats
		if _, err := fmt.Sscanf(line, prefix+" op=%d requests=%d received=%d sent=%d",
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
	runNativeStream(t, root, "rpc-read-only", "--read-only")
	// Exceed the 256 KiB page even with short metadata records.
	for i := range 2048 {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("%0110d", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	counts := runNativeStream(t, root, "rpc-files")
	if counts[2].requests != 1 || counts[5].requests != 8 || counts[6].requests != 8 {
		t.Fatalf("unexpected RPC counts: %v", counts)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 2048 {
		t.Fatalf("unexpected export entry count: %d, %v", len(entries), err)
	}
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
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	runNativeStream(t, root, "v3-read-only", "--read-only")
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
	if stats[fxpLStat].requests+stats[fxpStat].requests != 0 {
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
