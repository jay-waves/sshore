//go:build integration

package tests_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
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
	"github.com/jay-waves/sshore/internal/wsl"
	"golang.org/x/crypto/ssh"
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
		testConcurrentExec(t, peer)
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
		testWSLNativePTY(t, ctx, distro, linux, root)
	})
	t.Run("Tunnel", func(t *testing.T) {
		if client == "" {
			t.Skip("set SSHO_TEST_WINDOWS_CLIENT")
		}
		testWSLTunnel(t, ctx, distro, linux, client, port)
	})
}

func testConcurrentExec(t *testing.T, peer *sshio.Client) {
	t.Helper()
	timer := time.AfterFunc(10*time.Second, func() { peer.Close() })
	defer timer.Stop()
	start := func(command string) *sshio.Process {
		t.Helper()
		p, err := peer.Start("ssho dial --stdio", os.Stderr)
		if err != nil {
			t.Fatal(err)
		}
		var hello [1]byte
		if _, err := io.ReadFull(p, hello[:]); err != nil || hello[0] != 1 {
			t.Fatalf("exec greeting %x: %v", hello, err)
		}
		if _, err := sshio.ReadControlFrame(p, 65536); err != nil {
			t.Fatal(err)
		}
		req := fmt.Sprintf(`{"protocol_version":%d,"operation":"exec","argv":[%q]}`, sshio.ControlProtocolVersion, command)
		if err := sshio.WriteControlFrame(p, []byte(req), 65536); err != nil {
			t.Fatal(err)
		}
		return p
	}
	finish := func(p *sshio.Process, want string, status int) {
		t.Helper()
		out, err := io.ReadAll(p)
		if err != nil || string(out) != want {
			t.Fatalf("stdout %q, want %q: %v", out, want, err)
		}
		var exit *ssh.ExitError
		if err := p.Wait(); !errors.As(err, &exit) || exit.ExitStatus() != status {
			t.Fatalf("want exit %d, got %v", status, err)
		}
	}
	slow := start("cat; printf done; exit 17")
	cancelled := start("echo $$; exec sleep 20")
	var pid int
	if _, err := fmt.Fscanln(cancelled, &pid); err != nil || pid <= 0 {
		t.Fatalf("cancel target PID %d: %v", pid, err)
	}
	if _, err := io.WriteString(slow, "input"); err != nil {
		t.Fatal(err)
	}
	_ = cancelled.CloseAndWait()
	// A command that ignores stdin must exit without waiting for client EOF.
	finish(start("printf fast; exit 23"), "fast", 23)
	if err := slow.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	finish(slow, "inputdone", 17)
	probe := fmt.Sprintf("while kill -0 %d 2>/dev/null; do sleep 0.05; done; exit 19", pid)
	finish(start(probe), "", 19)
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

func testWSLNativePTY(t *testing.T, ctx context.Context, distro, linux, root string) {
	keys := filepath.Join("\\\\wsl.localhost\\"+distro, root)
	worker := fmt.Sprintf("systemd-run --user --scope --quiet -p Delegate=yes -- '%s/ssho-pty' --vsock --host-key '%s/host' --authorized-key '%s/client.pub'", linux, root, root)
	read := func(name string) []byte {
		data, err := os.ReadFile(filepath.Join(keys, name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	connect := func(host, key string) (*ssh.Client, error) {
		peer, _, _, _, err := ssh.ParseAuthorizedKey(read(host + ".pub"))
		if err != nil {
			t.Fatal(err)
		}
		signer, err := ssh.ParsePrivateKey(read(key))
		if err != nil {
			t.Fatal(err)
		}
		conn, err := wsl.Dial(ctx, distro, worker, os.Stderr)
		if err != nil {
			t.Fatal(err)
		}
		context.AfterFunc(ctx, func() { conn.Close() })
		cfg := &ssh.ClientConfig{User: "ssho", HostKeyCallback: ssh.FixedHostKey(peer), Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}}
		c, ch, r, err := ssh.NewClientConn(conn, "ssho-pty:22", cfg)
		if err != nil {
			return nil, err
		}
		return ssh.NewClient(c, ch, r), nil
	}
	client, err := connect("host", "client")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	open := func() *ssh.Session {
		s, err := client.NewSession()
		check(err)
		check(s.RequestPty("xterm", 33, 115, nil))
		return s
	}
	s := open()
	check(s.Setenv("SSHO_DIRECTORY", root))
	check(s.Setenv("SSHO_ID", "10000001"))
	for _, arg := range []string{"-c", "printf '%s|%s|%s|%s|%s|' \"$PWD\" \"$SSHO_ID\" \"$1\" \"$2\" \"$3\"; stty size", "sh", "a b", "a'b", ""} {
		check(s.Setenv("SSHO_ARG", arg))
	}
	want := root + "|10000001|a b|a'b||33 115"
	if out, err := s.Output("sh"); err != nil || strings.TrimSpace(string(out)) != want {
		t.Fatalf("managed startup %q: %v", out, err)
	}
	for _, pair := range [][2]string{{"other", "client"}, {"host", "other"}} {
		if other, err := connect(pair[0], pair[1]); err == nil {
			other.Close()
			t.Fatalf("accepted incorrect keys %v", pair)
		}
	}
	s = open()
	in, err := s.StdinPipe()
	check(err)
	out, err := s.StdoutPipe()
	check(err)
	check(s.Start("stty -echo; printf READY; read line; stty size; head -c 262144 /dev/zero; exit 37"))
	var ready [5]byte
	if _, err := io.ReadFull(out, ready[:]); err != nil || string(ready[:]) != "READY" {
		t.Fatalf("PTY startup %q: %v", ready, err)
	}
	check(s.WindowChange(41, 138))
	_, err = io.WriteString(in, "x\n")
	check(err)
	data, err := io.ReadAll(out)
	if err != nil || !bytes.Equal(data, append([]byte("41 138\r\n"), make([]byte, 262144)...)) {
		t.Fatalf("resize/drain: %d bytes, %v", len(data), err)
	}
	var exit *ssh.ExitError
	if err := s.Wait(); !errors.As(err, &exit) || exit.ExitStatus() != 37 {
		t.Fatalf("exit: %v", err)
	}
	// Keep a sibling active while cancelling a channel with a detached child.
	sibling := open()
	defer sibling.Close()
	check(sibling.Setenv("SSHO_ID", "10000002"))
	input, err := sibling.StdinPipe()
	check(err)
	output, err := sibling.StdoutPipe()
	check(err)
	check(sibling.Start(`stty -echo; printf READY; read line; printf '%s' "$SSHO_ID"`))
	if _, err := io.ReadFull(output, ready[:]); err != nil || string(ready[:]) != "READY" {
		t.Fatalf("sibling startup %q: %v", ready, err)
	}
	s = open()
	check(s.Setenv("SSHO_ID", "10000003"))
	out, err = s.StdoutPipe()
	check(err)
	check(s.Start(`setsid sleep 60 & echo $! $$ "$SSHO_ID"; exec cat /dev/zero`))
	var pid, writer int
	var id string
	_, err = fmt.Fscan(out, &pid, &writer, &id)
	check(err)
	if id != "10000003" {
		t.Fatalf("unexpected session ID %q", id)
	}
	// Leave stdout unread until the writer fills the 2 MiB SSH window
	// and stops making progress. Control traffic must still get through.
	stalled := `
last=0
while read -r key count < "/proc/$1/io"; do
    if [ "$key" = rchar: ] && [ "$count" -ge 2097152 ] && [ "$count" = "$last" ]; then
        exit 0
    fi
    last=$count
    sleep 0.05
done
exit 1`
	probe := exec.CommandContext(ctx, "wsl.exe", "-d", distro, "--exec",
		"timeout", "5", "sh", "-c", stalled, "sh", fmt.Sprint(writer))
	if output, err := probe.CombinedOutput(); err != nil {
		t.Fatalf("waiting for PTY backpressure: %v: %s", err, output)
	}
	check(s.Close())
	reaped := `while [ -e "/proc/$1" ] || [ -e "/proc/$2" ]; do sleep 0.05; done`
	probe = exec.CommandContext(ctx, "wsl.exe", "-d", distro, "--exec",
		"timeout", "5", "sh", "-c", reaped, "sh", fmt.Sprint(writer), fmt.Sprint(pid))
	if output, err := probe.CombinedOutput(); err != nil {
		t.Fatalf("waiting for writer %d and descendant %d: %v: %s", writer, pid, err, output)
	}
	_, err = io.WriteString(input, "resume\n")
	check(err)
	data, err = io.ReadAll(output)
	check(err)
	check(sibling.Wait())
	if string(data) != "10000002" {
		t.Fatalf("sibling after cancellation: %q", data)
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
