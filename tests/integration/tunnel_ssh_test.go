//go:build integration && (linux || windows)

package tests_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestTunnelSSH(t *testing.T) {
	capture, forward := os.Getenv("SSHO_CAPTURE_PROBE"), os.Getenv("SSHO_FORWARD")
	if forward == "" {
		t.Skip("set SSHO_FORWARD")
	}
	var scenarios []string
	if capture != "" {
		scenarios = append(scenarios, "forward", "occupied")
	}
	if os.Getenv("SSHO_TEST_EBPF_CAPTURE") != "" {
		scenarios = append(scenarios, "ebpf")
	}
	if len(scenarios) == 0 {
		t.Skip("set SSHO_CAPTURE_PROBE or SSHO_TEST_EBPF_CAPTURE")
	}
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			runTunnelSSH(t, scenario, capture, forward)
		})
	}
}

func runTunnelSSH(t *testing.T, scenario, capture, forward string) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	listen := func() *net.TCPListener {
		l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		check(err)
		t.Cleanup(func() { l.Close() })
		check(l.SetDeadline(deadline))
		return l
	}
	target, local := listen(), listen()
	live := scenario == "ebpf"
	worker, command := capture, "ssho-forward"
	if live {
		worker, command = forward, "ssho-capture"
	}
	cmd, sshd := nativeSSHCommand(t, ctx, worker)
	check(sshd.SetDeadline(deadline))
	protocol := "tcp"
	if live {
		protocol = "dns" // Both TCP and UDP on the same virtual address.
	}
	cmd.Args = append(cmd.Args, "--no-reconnect", "--protocol", protocol, "--target-host", "127.0.0.1")
	cmd.Args = append(cmd.Args, "--resource", strings.Repeat("a", 64))
	if !live {
		cmd.Env = append(os.Environ(), fmt.Sprintf("SSHO_PROBE_LISTEN=%d", local.Addr().(*net.TCPAddr).Port),
			fmt.Sprintf("SSHO_PROBE_TARGET=%d", target.Addr().(*net.TCPAddr).Port))
		if scenario != "occupied" {
			check(local.Close())
		}
	}
	cmd.Stdin, cmd.Stderr = strings.NewReader("test\n"), os.Stderr
	stdout, err := cmd.StdoutPipe()
	check(err)
	check(cmd.Start())
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			cmd.Wait()
		}
	}()
	ready := bufio.NewReader(stdout)
	check(sshd.serveExec(command, func(ch ssh.Channel, raw net.Conn) error {
		check(raw.SetDeadline(deadline))
		backend := forward
		if live {
			backend = os.Getenv("SSHO_TEST_EBPF_CAPTURE")
		}
		peer := exec.CommandContext(ctx, backend)
		peer.Stdin, peer.Stdout, peer.Stderr = ch, ch, os.Stderr
		check(peer.Start())
		defer func() {
			raw.Close()
			if t.Failed() {
				cancel()
				peer.Wait()
				return
			}
			// Closing the SSH socket can interrupt the final stdout copy.
			if err := peer.Wait(); !errors.Is(err, net.ErrClosed) {
				check(err)
			}
		}()
		line, err := ready.ReadString('\n')
		if scenario == "occupied" {
			if err != io.EOF || line != "" {
				t.Fatalf("occupied listener announced %q: %v", line, err)
			}
			return nil
		}
		check(err)
		address := local.Addr().String()
		if live {
			host := strings.TrimPrefix(strings.TrimSpace(line), "READY ")
			if !strings.HasPrefix(host, "127.9.") || net.ParseIP(host) == nil {
				t.Fatalf("invalid capture address %q", line)
			}
			address = net.JoinHostPort(host, fmt.Sprint(target.Addr().(*net.TCPAddr).Port))
			checkCapturedUDP(t, host)
		} else if !strings.HasPrefix(line, "READY 127.9.") {
			t.Fatalf("forward readiness %q", line)
		}
		// An optional probe running as a different account must reach a
		// local listener on the same address without entering the tunnel.
		if probe := os.Getenv("SSHO_TEST_EBPF_OTHER_CLIENT"); live && probe != "" {
			localOnly, err := net.Listen("tcp4", address)
			check(err)
			defer localOnly.Close()
			check(localOnly.(*net.TCPListener).SetDeadline(time.Now().Add(3 * time.Second)))
			check(exec.CommandContext(ctx, probe, address).Run())
			direct, err := localOnly.Accept()
			check(err)
			direct.Close()
		}
		client, err := net.DialTimeout("tcp4", address, time.Second)
		check(err)
		defer client.Close()
		check(client.SetDeadline(deadline))
		server, err := target.AcceptTCP()
		check(err)
		defer server.Close()
		check(server.SetDeadline(deadline))
		_, err = io.WriteString(client, "test")
		check(err)
		check(client.(*net.TCPConn).CloseWrite())
		data, err := io.ReadAll(server)
		check(err)
		if string(data) != "test" {
			t.Fatalf("request %q", data)
		}
		_, err = io.WriteString(server, "tail")
		check(err)
		check(server.CloseWrite())
		data, err = io.ReadAll(client)
		check(err)
		if string(data) != "tail" {
			t.Fatalf("response %q", data)
		}
		return nil
	}))
	extra, err := io.ReadAll(ready)
	check(err)
	exit := cmd.Wait()
	check(ctx.Err())
	if len(extra) != 0 || exit == nil {
		t.Fatalf("expected failure without further readiness, got %q, %v", extra, exit)
	}
	if scenario == "forward" {
		reused, err := net.Listen("tcp4", local.Addr().String())
		check(err)
		reused.Close()
	}
}

// Connected UDP uses connect4, while WriteToUDP uses sendmsg4.
func checkCapturedUDP(t *testing.T, host string) {
	t.Helper()
	target, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	dst := &net.UDPAddr{IP: net.ParseIP(host), Port: target.LocalAddr().(*net.UDPAddr).Port}
	for _, connected := range []bool{false, true} {
		var client *net.UDPConn
		if connected {
			client, err = net.DialUDP("udp4", nil, dst)
		} else {
			client, err = net.ListenUDP("udp4", nil)
		}
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		deadline := time.Now().Add(2 * time.Second)
		target.SetDeadline(deadline)
		client.SetDeadline(deadline)
		if connected {
			_, err = client.Write([]byte("query"))
		} else {
			_, err = client.WriteToUDP([]byte("query"), dst)
		}
		if err != nil {
			t.Fatal(err)
		}
		var buf [32]byte
		n, from, err := target.ReadFromUDP(buf[:])
		if err != nil || string(buf[:n]) != "query" {
			t.Fatalf("UDP connected=%t request: %q %v", connected, buf[:n], err)
		}
		if _, err := target.WriteToUDP([]byte("reply"), from); err != nil {
			t.Fatal(err)
		}
		n, from, err = client.ReadFromUDP(buf[:])
		if err != nil || string(buf[:n]) != "reply" || from.String() != dst.String() {
			t.Fatalf("UDP connected=%t reply: %q from %v, want %v: %v", connected, buf[:n], from, dst, err)
		}
	}
}
