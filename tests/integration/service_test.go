//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jay-waves/sshore/internal/tmux"
	"github.com/jay-waves/sshore/pty/legacy/ssh"
)

func TestServiceProtocol(t *testing.T) {
	binary := integrationClient(t)
	t.Setenv("SSHO_HOME", filepath.Join(t.TempDir(), "isolated"))
	for _, peer := range []uint32{0, ssh.ControlProtocolVersion, ssh.ControlProtocolVersion + 1} {
		request, _ := json.Marshal(struct {
			Operation string `json:"operation"`
			Protocol  uint32 `json:"protocol_version,omitempty"`
		}{"daemon-endpoint", peer})
		var stdin bytes.Buffer
		if err := ssh.WriteControlFrame(&stdin, request, 4096); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), binary, "service")
		cmd.Stdin = &stdin
		output, runErr := cmd.Output()
		if len(output) == 0 || output[0] != 1 {
			t.Fatalf("no greeting: %v", runErr)
		}
		frames := bytes.NewReader(output[1:])
		var reply struct {
			Type     string `json:"type"`
			Protocol uint32 `json:"protocol_version"`
		}
		read := func() {
			t.Helper()
			body, err := ssh.ReadControlFrame(frames, 4096)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(body, &reply); err != nil {
				t.Fatal(err)
			}
		}
		read()
		if reply.Protocol != ssh.ControlProtocolVersion {
			t.Fatalf("bad greeting: %+v", reply)
		}
		read()
		if peer == ssh.ControlProtocolVersion {
			if runErr != nil || reply.Type != "" {
				t.Fatalf("matching protocol rejected: %v", runErr)
			}
		} else if runErr == nil || reply.Type != "fatal" {
			t.Fatalf("dispatched protocol %d", peer)
		}
	}
}

func TestShellStartupExpiresWithoutAttachment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var manager tmux.Manager
		s, err := manager.Create(tmux.SessionConfig{StartTimeout: 30 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		time.Sleep(29 * time.Second)
		select {
		case <-s.Done():
			t.Fatal("expired before startup deadline")
		default:
		}
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-s.Done():
		default:
			t.Fatal("unused shell did not expire")
		}
	})
}
