//go:build integration && (linux || windows)

package tests_test

import (
	"bufio"
	"context"
	"encoding/binary"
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
	scenarios := []string{"forward", "reverse", "rejected", "occupied"}
	if os.Getenv("SSHO_TEST_EBPF_CAPTURE") != "" {
		scenarios = append(scenarios, "ebpf")
	}
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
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
			reverse := live || scenario == "reverse" || scenario == "rejected"
			worker, command := capture, "ssho-forward"
			if reverse {
				worker, command = forward, "ssho-capture"
			}
			cmd, listener, config := nativeSSHCommand(t, ctx, worker)
			check(listener.(*net.TCPListener).SetDeadline(deadline))
			cmd.Args = append(cmd.Args, "--no-reconnect", "--protocol", "tcp", "--target-host", "127.0.0.1")
			resource := strings.Repeat("a", 64)
			if reverse {
				cmd.Args = append(cmd.Args, "--resource", resource)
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
			check(serveNativeSSH(listener, config, command, func(ch ssh.Channel, raw net.Conn) error {
				check(raw.SetDeadline(deadline))
				if reverse && !live {
					// Emulate the Linux capture peer without installing eBPF rules.
					// The initiator sends SYN and DATA|FIN together. Hashicorp
					// yamux can lose the pending ACK if FIN precedes AcceptStream.
					// Model the native peer directly for this single exchange.
					type header struct {
						Version, Type  uint8
						Flags          uint16
						Stream, Length uint32
					}
					const (
						data          = 0
						windowUpdate  = 1
						syn, ack, fin = 1, 2, 4
						window        = 256 << 10
					)
					expect := func(want header) {
						t.Helper()
						var got header
						check(binary.Read(ch, binary.BigEndian, &got))
						if got != want {
							t.Fatalf("setup header %+v, want %+v", got, want)
						}
					}
					expect(header{0, windowUpdate, syn, 1, window})
					check(binary.Write(ch, binary.BigEndian, header{0, windowUpdate, ack, 1, window}))
					expect(header{0, data, fin, 1, 69})
					var request [69]byte
					_, err = io.ReadFull(ch, request[:])
					check(err)
					if string(request[:]) != "\x01\x01\x01\x00\x00"+resource {
						t.Fatalf("unexpected reverse setup %x", request)
					}
					if scenario == "rejected" {
						return raw.Close()
					}
					check(binary.Write(ch, binary.BigEndian, header{0, data, fin, 1, 3}))
					_, err = ch.Write([]byte{1, 0, 42})
					check(err)
					line, err := ready.ReadString('\n')
					if err != nil {
						t.Fatalf("reverse readiness %q: %v (worker: %v)", line, err, cmd.Wait())
					}

					if strings.TrimSpace(line) != "READY 127.9.0.42" {
						t.Fatalf("reverse readiness %q", line)
					}
					return raw.Close()
				}
				backend := forward
				if live {
					backend = os.Getenv("SSHO_TEST_EBPF_CAPTURE")
				}
				peer := exec.CommandContext(ctx, backend)
				peer.Stdin, peer.Stdout, peer.Stderr = ch, ch, os.Stderr
				check(peer.Start())
				defer func() {
					raw.Close()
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
		})
	}
}
