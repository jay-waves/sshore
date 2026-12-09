//go:build integration

package tests_test

import (
	"bytes"
	"context"
	"encoding/gob"
	"net"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestMountWorkerShutdown(t *testing.T) {
	binary := os.Getenv("SSHO_TEST_OPENSSH")
	if binary == "" {
		t.Skip("set SSHO_TEST_OPENSSH to a Linux release build")
	}
	for _, stop := range []string{"SIGTERM", "owner EOF"} {
		t.Run(stop, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			peer, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			deadline, _ := ctx.Deadline()
			peer.SetDeadline(deadline)
			var config struct {
				UID   uint32
				Mount struct {
					Host, Name, Mountpoint, Remote string
					SSH                            []string
				}
			}
			config.UID = 0xab123456
			config.Mount.Host, config.Mount.Name = "127.0.0.1", "test-worker"
			config.Mount.Mountpoint, config.Mount.Remote = t.TempDir(), "/"
			config.Mount.SSH = []string{"-F", "none", "-p", strconv.Itoa(peer.Addr().(*net.TCPAddr).Port)}
			cmd := exec.CommandContext(ctx, binary, "daemon", "mount")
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
			if err := gob.NewEncoder(input).Encode(config); err != nil {
				t.Fatal(err)
			}
			// Accept without sending an SSH banner. The worker owns a connection
			// but cannot finish startup until cancellation interrupts the handshake.
			conn, err := peer.Accept()
			if err != nil {
				_ = cmd.Wait()
				t.Fatalf("worker did not connect to SSH: %v\n%s", err, &diagnostic)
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
				Error string
			}
			err = gob.NewDecoder(&output).Decode(&reply)
			if cmd.ProcessState.ExitCode() != 1 || err != nil || reply.Error == "" {
				t.Fatalf("expected a reported startup failure, got %v and %+v (%v)\n%s", cmd.ProcessState, reply, err, &diagnostic)
			}
		})
	}
}
