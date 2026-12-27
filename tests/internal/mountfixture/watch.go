package mountfixture

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// RunProbe connects the native workers over an optionally rate-limited pipe.
func RunProbe(t testing.TB, scenario string, count int, wrap func(net.Conn) net.Conn) []byte {
	t.Helper()
	probe, server := os.Getenv("SSHO_SFTP_PROBE"), os.Getenv("SSHO_FS_SERVER")
	if probe == "" || server == "" {
		t.Skip("set SSHO_SFTP_PROBE and SSHO_FS_SERVER")
	}
	root := t.TempDir()
	bulk := make([]byte, 2<<20)
	if scenario != "watch" && scenario != "watch-reset" {
		// Keep compression from bypassing the benchmark's bandwidth limit.
		rand.Read(bulk)
	}
	if err := os.WriteFile(filepath.Join(root, "bulk"), bulk, 0600); err != nil {
		t.Fatal(err)
	}
	// Writable sessions bypass the read-only metadata cache during foreground benchmarks.
	item := []byte("short document")
	var options []string
	if strings.HasPrefix(scenario, "watch") {
		item = nil
		options = []string{"--read-only"}
	}
	if err := os.WriteFile(filepath.Join(root, "item"), item, 0600); err != nil {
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
		done <- ServeNative(ctx, server, root, peer, options...)
	}()
	cmd := exec.CommandContext(ctx, probe)
	cmd.Env = append(os.Environ(), "SSHO_MOUNT_SCENARIO="+scenario, "SSHO_MOUNT_COUNT="+strconv.Itoa(count))
	cmd.Dir = root
	var log bytes.Buffer
	cmd.Stdout, cmd.Stderr = local, &log
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer input.Close()
		_, _ = io.Copy(input, local)
	}()
	err = cmd.Wait()
	local.Close()
	if serverErr := <-done; err != nil || serverErr != nil {
		t.Fatalf("mount probe: %v, export: %v: %s", err, serverErr, log.String())
	}
	return log.Bytes()
}
