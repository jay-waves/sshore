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
		t.Skip("set SSHO_TEST_WSL_DISTRO to a registered distribution with the native tunnel worker and python3")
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
	const ip = "127.9.42.17"
	worker := exec.CommandContext(ctx, filepath.Join(filepath.Dir(binary), "ssho-tunnel.exe"),
		"--mode", "client", "--wsl", distro, "--local-port", "0",
		"--target-host", "127.0.0.2", "--protocol", "udp", "--divert-ip", ip)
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
	if line, err := bufio.NewReader(ready).ReadString('\n'); err != nil || strings.TrimSpace(line) != "READY" {
		t.Fatalf("WSL tunnel startup %q: %v", line, err)
	}
	echo := exec.CommandContext(ctx, "wsl.exe", "-d", distro, "--exec", "python3", "-c", `import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.settimeout(10)
s.bind(("127.0.0.2", 0))
print(s.getsockname()[1], flush=True)
data, peer = s.recvfrom(128)
s.sendto(data, peer)`)
	echo.Stderr = os.Stderr
	stdout, err := echo.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := echo.Start(); err != nil {
		t.Fatal(err)
	}
	defer echo.Wait()
	port, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("udp4", net.JoinHostPort(ip, strings.TrimSpace(port)))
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
