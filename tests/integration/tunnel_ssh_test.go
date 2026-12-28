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
	capture, forward := os.Getenv("SSHO_CAPTURE"), os.Getenv("SSHO_FORWARD")
	if capture == "" || forward == "" {
		t.Skip("set SSHO_CAPTURE and SSHO_FORWARD to the native workers")
	}
	scenarios := []string{"forward", "occupied"}
	if os.Getenv("SSHO_TEST_EBPF_CAPTURE") != "" {
		scenarios = append(scenarios, "ebpf")
	}
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			runTunnelSSH(t, scenario, "tcp", 12*time.Second, func(address string, target *net.TCPListener, deadline time.Time) {
				check := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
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
			})
		})
	}
}

func runTunnelSSH(t testing.TB, scenario, protocol string, timeout time.Duration, exercise func(string, *net.TCPListener, time.Time)) {
	capture, forward := os.Getenv("SSHO_CAPTURE"), os.Getenv("SSHO_FORWARD")
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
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
	cmd.Args = append(cmd.Args, "--no-reconnect", "--protocol", protocol, "--target-host", "127.0.0.1")
	if live {
		cmd.Args = append(cmd.Args, "--resource", strings.Repeat("a", 64))
	} else {
		cmd.Args = append(cmd.Args, "--local-port", fmt.Sprint(local.Addr().(*net.TCPAddr).Port),
			"--target-port", fmt.Sprint(target.Addr().(*net.TCPAddr).Port))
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
		if _, ok := t.(*testing.B); ok {
			t.Logf("initiator PID %d, peer PID %d", cmd.Process.Pid, peer.Process.Pid)
		}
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
		} else if strings.TrimSpace(line) != "READY" {
			t.Fatalf("forward readiness %q", line)
		}
		exercise(address, target, deadline)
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
