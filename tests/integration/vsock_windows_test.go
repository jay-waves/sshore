//go:build integration

package tests_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
)

func startWSLEcho(t *testing.T, distro, protocol string) (string, string) {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "echo")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./testdata/wsl_echo.go")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build echo: %v\n%s", err, out)
	}
	path, err := exec.CommandContext(t.Context(), "wsl.exe", "-d", distro, "--exec", "wslpath", "-u", binary).Output()
	if err != nil {
		t.Fatal(err)
	}
	// Keep stdin open until cleanup so the guest can remove its private keys.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, "wsl.exe", "-d", distro, "--exec", strings.TrimSpace(string(path)), protocol)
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
	var root, port string
	if _, err := fmt.Fscanln(out, &root, &port); err != nil {
		t.Fatal(err)
	}
	return root, port
}

func TestWSLPlainConsole(t *testing.T) {
	distro, client := os.Getenv("SSHO_TEST_WSL_DISTRO"), os.Getenv("SSHO_TEST_WINDOWS_CLIENT")
	if distro == "" || client == "" {
		t.Skip("set SSHO_TEST_WSL_DISTRO and SSHO_TEST_WINDOWS_CLIENT")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(filepath.Dir(client), "ssho-pty.exe"),
		"--plain-wsl", distro, "--", "sh", "-c",
		`[ "$#" = 2 ] && [ "$1" = "a b'c" ] && [ -z "$2" ] && exit 37`, "sh", "a b'c", "")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 37 {
		t.Fatalf("expected exit 37 from WSL console, got %v", err)
	}
}

func TestWSLVSock(t *testing.T) {
	distro, linux := os.Getenv("SSHO_TEST_WSL_DISTRO"), os.Getenv("SSHO_TEST_WSL_BIN")
	if distro == "" || linux == "" {
		t.Skip("set SSHO_TEST_WSL_DISTRO and SSHO_TEST_WSL_BIN")
	}
	if !strings.HasPrefix(linux, "/") || strings.Contains(linux, "'") {
		t.Fatalf("expected an absolute Linux bin directory without quotes, got %q", linux)
	}
	root, port := startWSLEcho(t, distro, "tcp")
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	t.Run("AccountChannels", func(t *testing.T) {
		peer, err := sshio.DialWSL(ctx, distro, "'"+linux+"/ssho'", os.Stderr)
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Close()
		service, err := peer.Start("ssho dial --stdio", os.Stderr)
		if err != nil {
			t.Fatal(err)
		}
		var hello [1]byte
		if _, err := io.ReadFull(service, hello[:]); err != nil || hello[0] != 1 {
			t.Fatalf("service greeting %x: %v", hello, err)
		}
		if other, err := peer.Start("sh", os.Stderr); err == nil {
			other.Close()
			t.Fatal("account endpoint accepted an unrelated command")
		}
		if other, err := peer.DialTCP(ctx, "127.0.0.2:"+port); err == nil {
			other.Close()
			t.Fatal("account endpoint accepted another destination")
		}
		var streams [2]net.Conn
		for i := range streams {
			stream, err := peer.DialTCP(ctx, "127.0.0.1:"+port)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			streams[i] = stream
		}
		// Ending setup must leave both forwarding channels usable.
		service.Close()
		for i, name := range []string{"owner", "attachment"} {
			stream := streams[i]
			if _, err := io.WriteString(stream, name); err != nil {
				t.Fatal(err)
			}
			got := make([]byte, len(name))
			if _, err := io.ReadFull(stream, got); err != nil || string(got) != name {
				t.Fatalf("stream %q: %v", got, err)
			}
		}
	})

	client := os.Getenv("SSHO_TEST_WINDOWS_CLIENT")
	t.Run("NativePTY", func(t *testing.T) {
		if client == "" {
			t.Skip("set SSHO_TEST_WINDOWS_CLIENT")
		}
		testWSLNativePTY(t, ctx, distro, linux, client, root)
	})
	t.Run("Tunnel", func(t *testing.T) {
		if client == "" {
			t.Skip("set SSHO_TEST_WINDOWS_CLIENT")
		}
		testWSLTunnel(t, ctx, distro, linux, client, port)
	})
}

func startWSLCommand(t *testing.T, cmd *exec.Cmd) (io.Writer, *bufio.Reader) {
	t.Helper()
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
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	return in, bufio.NewReader(out)
}

func testWSLNativePTY(t *testing.T, ctx context.Context, distro, linux, client, root string) {
	keys := filepath.Join("\\\\wsl.localhost\\"+distro, root)
	worker := fmt.Sprintf("systemd-run --user --scope --quiet -p Delegate=yes -- '%s/ssho-pty' --vsock --host-key '%s/host' --authorized-key '%s/client.pub'", linux, root, root)
	workerCommand := func(host, key string, args ...string) *exec.Cmd {
		base := []string{"--wsl", distro, "--worker", worker, "--peer-key", filepath.Join(keys, host+".pub"), "--client-key", filepath.Join(keys, key)}
		return exec.CommandContext(ctx, filepath.Join(filepath.Dir(client), "ssho-pty.exe"), append(base, args...)...)
	}
	launch := func(host, key, command string) *exec.Cmd {
		return workerCommand(host, key, "--exec", command)
	}
	t.Run("Startup", func(t *testing.T) {
		cmd := workerCommand("host", "client", "--directory", root, "--task-id", "10000001", "--cols", "115", "--rows", "33", "--",
			"sh", "-c", "printf '%s|%s|%s|%s|%s|' \"$PWD\" \"$SSHO_ID\" \"$1\" \"$2\" \"$3\"; stty size", "sh", "a b", "a'b", "")
		want := root + "|10000001|a b|a'b||33 115"
		if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != want {
			t.Fatalf("managed startup %q: %v", out, err)
		}
	})
	for _, pair := range [][2]string{{"other", "client"}, {"host", "other"}} {
		cmd := launch(pair[0], pair[1], "printf unexpected")
		if out, err := cmd.Output(); err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 || len(out) != 0 {
			t.Fatalf("key rejection %v: %q %v", pair, out, err)
		}
	}
	cmd := launch("host", "client", "stty -echo; printf READY; read line; stty size; head -c 262144 /dev/zero; exit 37")
	in, out := startWSLCommand(t, cmd)
	var ready [5]byte
	if _, err := io.ReadFull(out, ready[:]); err != nil || string(ready[:]) != "READY" {
		t.Fatalf("PTY startup %q: %v", ready, err)
	}
	if _, err := io.WriteString(in, "R\x00\x04\x00\x8a\x00\x29D\x00\x02x\n"); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(out)
	if err != nil || !bytes.Equal(data, append([]byte("41 138\r\n"), make([]byte, 262144)...)) {
		t.Fatalf("resize/drain: %d bytes, %v", len(data), err)
	}
	if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 37 {
		t.Fatalf("exit: %v", err)
	}

	cmd = launch("host", "client", "setsid sleep 60 & echo $!; wait")
	in, out = startWSLCommand(t, cmd)
	var pid int
	if _, err := fmt.Fscan(out, &pid); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(in, "X\x00\x00"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := exec.CommandContext(ctx, "wsl.exe", "-d", distro, "--exec", "test", "!", "-e", fmt.Sprintf("/proc/%d", pid)).Run(); err != nil {
		t.Fatalf("descendant %d: %v", pid, err)
	}
}

func testWSLTunnel(t *testing.T, ctx context.Context, distro, linux, client, port string) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	_, local, _ := net.SplitHostPort(addr)
	capture := exec.CommandContext(ctx, filepath.Join(filepath.Dir(client), "ssho-capture.exe"), "--wsl", distro, "--worker", linux+"/ssho-forward", "--local-port", local, "--target-host", "127.0.0.1", "--target-port", port, "--protocol", "tcp")
	_, out := startWSLCommand(t, capture)
	if line, err := out.ReadString('\n'); err != nil || strings.TrimSpace(line) != "READY" {
		t.Fatalf("capture %q: %v", line, err)
	}
	t.Run("TCP", func(t *testing.T) {
		for _, size := range []int{1, 8192, 65537, 196608, 524288} {
			t.Run(fmt.Sprint(size), func(t *testing.T) {
				t.Parallel()
				c, err := net.DialTimeout("tcp4", addr, 8*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				c.SetDeadline(time.Now().Add(8 * time.Second))
				sent, got := make([]byte, size), make([]byte, size)
				rand.Read(sent)
				if _, err := c.Write(sent); err != nil {
					t.Fatal(err)
				}
				if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, sent) {
					t.Fatalf("echo: %v", err)
				}
			})
		}
	})
}
