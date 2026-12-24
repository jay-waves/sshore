//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/jay-waves/sshore/internal/ssh"
)

func TestServiceProtocol(t *testing.T) {
	binary := integrationClient(t)
	t.Setenv("SSHO_HOME", filepath.Join(t.TempDir(), "isolated"))
	for _, peer := range []uint32{0, ssh.ControlProtocolVersion, ssh.ControlProtocolVersion + 1} {
		request, _ := json.Marshal(struct {
			Operation string `json:"operation"`
			Protocol  uint32 `json:"protocol_version,omitempty"`
		}{"resolve", peer})
		var stdin bytes.Buffer
		if err := ssh.WriteControlFrame(&stdin, request, 4096); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), binary, "dial", "--stdio")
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
