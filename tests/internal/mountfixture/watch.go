package mnt

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// RunWatch connects two native workers. Go owns the carrier so compression
// and bandwidth limits can be exercised without changing the SFTP codec.
func RunWatch(t testing.TB, scenario string, count int, compress bool, wrap func(net.Conn) net.Conn) []byte {
	t.Helper()
	probe, server := os.Getenv("SSHO_SFTP_PROBE"), os.Getenv("SSHO_FS_SERVER")
	if probe == "" || server == "" {
		t.Skip("set SSHO_SFTP_PROBE and SSHO_FS_SERVER")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "bulk"), make([]byte, 2<<20), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "item"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	probe, err := filepath.Abs(probe)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second+time.Duration(count)*time.Second)
	defer cancel()
	local, peer := net.Pipe()
	defer local.Close()
	context.AfterFunc(ctx, func() { local.Close() })
	if wrap != nil {
		peer = wrap(peer)
	}
	done := make(chan error, 1)
	go func() {
		done <- ServeNative(ctx, server, root, SFTPStream(peer, compress), "--read-only")
	}()
	stream := SFTPStream(local, compress)
	cmd := exec.CommandContext(ctx, probe)
	cmd.Env = append(os.Environ(), "SSHO_MOUNT_SCENARIO="+scenario, "SSHO_WATCH_COUNT="+strconv.Itoa(count))
	cmd.Dir = root
	var log bytes.Buffer
	cmd.Stdout, cmd.Stderr = stream, &log
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer input.Close()
		_, _ = io.Copy(input, stream)
	}()
	err = cmd.Wait()
	local.Close()
	if serverErr := <-done; err != nil || serverErr != nil {
		t.Fatalf("watch probe: %v, export: %v: %s", err, serverErr, log.String())
	}
	return log.Bytes()
}
