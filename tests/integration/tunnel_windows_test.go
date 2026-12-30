//go:build integration

package tests_test

import (
	"bufio"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/wsl"
)

func TestTunnelWSLLoopback(t *testing.T) {
	distro := os.Getenv("SSHO_TEST_WSL_DISTRO")
	if distro == "" {
		t.Skip("set SSHO_TEST_WSL_DISTRO to a registered distribution with the native tunnel worker")
	}
	if ok, err := wsl.IsRegistered(distro); err != nil || !ok {
		t.Fatalf("WSL distribution %q unavailable: %v", distro, err)
	}
	binary := os.Getenv("SSHO_TEST_WINDOWS_CLIENT")
	if binary == "" {
		t.Skip("set SSHO_TEST_WINDOWS_CLIENT on an elevated Windows runner")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	worker := exec.CommandContext(ctx, filepath.Join(filepath.Dir(binary), "ssho-capture.exe"),
		"--wsl", distro, "--resource", strings.Repeat("c", 64),
		"--target-host", "127.0.0.2", "--protocol", "udp")
	worker.Stderr = os.Stderr
	ready, err := worker.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		_ = worker.Wait()
	}()
	line, err := bufio.NewReader(ready).ReadString('\n')
	ip := strings.TrimSpace(strings.TrimPrefix(line, "READY "))
	if err != nil || !strings.HasPrefix(ip, "127.9.") {
		t.Fatalf("WSL tunnel startup %q: %v", line, err)
	}
	_, port := startWSLEcho(t, distro, "udp")
	conn, err := net.Dial("udp4", net.JoinHostPort(ip, port))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("probe")); err != nil {
		t.Fatal(err)
	}
	var buf [128]byte
	if n, err := conn.Read(buf[:]); err != nil || string(buf[:n]) != "probe" {
		t.Fatalf("WSL UDP echo %q: %v", buf[:n], err)
	}
}
