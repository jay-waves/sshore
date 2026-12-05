//go:build integration

package tests_test

import (
	"fmt"
	"io"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func testWindowsOriginApproval(t *testing.T, host string, command func(...string) *exec.Cmd, run func(*testing.T, string, func(func(string), terminalWait))) {
	t.Helper()
	endpoint := host + ":ci-origin"
	service, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	reserved, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	forwardPort := reserved.Addr().(*net.TCPAddr).Port
	reserved.Close()

	var forwardID string
	defer func() {
		if forwardID != "" {
			windowsRun(t, command("kill", forwardID))
		}
	}()

	run(t, endpoint, func(send func(string), wait terminalWait) {
		wait("Connected " + endpoint)
		send("set RESULT=ORIGIN\r")
		send("mkdir ci-origin-first\r")
		send("ssho mount :ci-origin-first :: --read-only\r")
		wait("Mountpoint (Enter to approve", true)
		send("\x03")
		wait("approval cancelled")
		wait("C:\\Users\\sshore-fixture>", true)

		send(fmt.Sprintf("ssho fwd :%d ::%d\r", service.Addr().(*net.TCPAddr).Port, forwardPort))
		wait("Local target port (Enter to approve, Ctrl-C to cancel):", true)
		send("\r")
		wait("Started forward/")
		task := strings.TrimSuffix(wait(":"), ":")
		forwardID = task
		wait("C:\\Users\\sshore-fixture>", true)
		send("exit\r")
	})

	client, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", forwardPort), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_ = service.SetDeadline(time.Now().Add(5 * time.Second))
	backend, err := service.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(backend, "approved forward"); err != nil {
		backend.Close()
		t.Fatal(err)
	}
	backend.Close()
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if data, err := io.ReadAll(client); err != nil || string(data) != "approved forward" {
		t.Fatalf("forward response: %q (%v)", data, err)
	}
}
