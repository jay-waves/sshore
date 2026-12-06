//go:build integration

package tests_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestResourceWorkerShutdown(t *testing.T) {
	binary := os.Getenv("SSHO_TEST_OPENSSH")
	if binary == "" {
		t.Skip("set SSHO_TEST_OPENSSH to a Linux release build")
	}
	for _, kind := range []string{"mount", "forward", "network"} {
		for _, stop := range []string{"SIGTERM", "owner EOF"} {
			t.Run(kind+"/"+stop, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				peer, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					t.Fatal(err)
				}
				defer peer.Close()
				deadline, _ := ctx.Deadline()
				peer.SetDeadline(deadline)
				options := map[string]any{"Host": "127.0.0.1", "Name": "test-worker", "SSH": []string{"-F", "none", "-p", strconv.Itoa(peer.Addr().(*net.TCPAddr).Port)}}
				key := "Mount"
				switch kind {
				case "forward":
					key = "Forward"
					options["Rule"] = map[string]any{"local_port": 1234, "remote_port": 1234, "reverse": true}
				case "network":
					key = "Network"
					// networkAddress("127.0.0.1") keeps the worker on the startup
					// path until the missing SSH banner is interrupted below.
					options["IP"] = "100.116.47.105"
				default:
					options["Mountpoint"], options["Remote"] = t.TempDir(), "/"
				}
				cmd := exec.CommandContext(ctx, binary, "daemon", kind)
				input, err := cmd.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				defer input.Close()
				var output, diagnostic bytes.Buffer
				cmd.Stdout, cmd.Stderr = &output, &diagnostic
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if cmd.ProcessState == nil {
						_ = cmd.Process.Kill()
						_ = cmd.Wait()
					}
				})
				if err := json.NewEncoder(input).Encode(map[string]any{"UID": uint32(0xab123456), key: options}); err != nil {
					t.Fatal(err)
				}
				// Accept without sending an SSH banner. The worker owns a connection
				// but cannot finish startup until cancellation interrupts the handshake.
				conn, err := peer.Accept()
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				if stop == "SIGTERM" {
					err = cmd.Process.Signal(syscall.SIGTERM)
				} else {
					err = input.Close()
				}
				if err != nil {
					t.Fatal(err)
				}
				_ = cmd.Wait()
				var reply struct {
					Error string `json:"error"`
				}
				err = json.Unmarshal(output.Bytes(), &reply)
				if cmd.ProcessState.ExitCode() != 1 || err != nil || reply.Error == "" {
					t.Fatalf("expected a reported startup failure, got %v and %q (%v)\n%s", cmd.ProcessState, &output, err, &diagnostic)
				}
			})
		}
	}
}
