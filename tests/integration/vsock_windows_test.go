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

func TestWSLVSock(t *testing.T) {
	distro, linux := os.Getenv("SSHO_TEST_WSL_DISTRO"), os.Getenv("SSHO_TEST_WSL_BIN")
	if distro == "" || linux == "" {
		t.Skip("set SSHO_TEST_WSL_DISTRO and SSHO_TEST_WSL_BIN")
	}
	if !strings.HasPrefix(linux, "/") || strings.Contains(linux, "'") {
		t.Fatalf("expected an absolute Linux bin directory without quotes, got %q", linux)
	}
	_, port := startWSLEcho(t, distro, "tcp")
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
		testConcurrentExec(t, peer, "ssho dial --stdio", "echo $$; exec sleep 20")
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

func testWSLTunnel(t *testing.T, ctx context.Context, distro, linux, client, port string) {
	capture := exec.CommandContext(ctx, filepath.Join(filepath.Dir(client), "ssho-capture.exe"), "--wsl", distro, "--worker", linux+"/ssho-forward", "--resource", strings.Repeat("b", 64), "--target-host", "127.0.0.1", "--protocol", "tcp")
	_, out := startWSLCommand(t, capture)
	line, err := out.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "READY 127.9.") {
		t.Fatalf("capture %q: %v", line, err)
	}
	addr := net.JoinHostPort(strings.TrimSpace(strings.TrimPrefix(line, "READY ")), port)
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

func TestWSLLoginResume(t *testing.T) {
	distro := os.Getenv("SSHO_TEST_WSL_DISTRO")
	if distro == "" {
		t.Skip("set SSHO_TEST_WSL_DISTRO with a matching guest installation")
	}
	ctx, command := windowsClient(t)
	var id string
	login := func(cmd *exec.Cmd, script, marker string) {
		t.Helper()
		out, err := runWindowsTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
			wait("\x1b]0;ssho: " + distro + ":")
			current := strings.TrimSuffix(wait("\a"), "\a")
			if len(current) != 8 || (id != "" && current != id) {
				t.Fatalf("unexpected task %q, previous %q", current, id)
			}
			if id == "" {
				id = current
				t.Cleanup(func() {
					if id != "" {
						command("kill", id).Run()
					}
				})
			}
			send(script + "\r")
			wait(marker)
			send("\x02d")
			wait("Detached from ")
		})
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	login(command("screen", distro, "--no-login", "--no-profile"), "export WSL_CHECK=retained; printf 'ready_%s\\n' ok", "ready_ok")
	if out := windowsRun(t, command("ps")); !bytes.Contains(out, []byte(id)) {
		t.Fatalf("missing %s: %s", id, out)
	}
	login(command("attach", id), `printf 'state_%s\n' "$WSL_CHECK"`, "state_retained")
	windowsRun(t, command("kill", id))
	id = ""
}
