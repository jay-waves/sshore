package main

import (
	"bytes"
	"slices"
	"testing"

	"github.com/jay-waves/sshore/internal/ssh"
)

func TestSetupReadyNeedsNoMode(t *testing.T) {
	var wire bytes.Buffer
	if err := writeMessage(&wire, message{Type: "setup_ready", Setup: &shellSetup{}}); err != nil {
		t.Fatal(err)
	}
	reply, err := negotiateSetup(&wire, nil)
	if err != nil || reply.Setup == nil {
		t.Fatalf("setup reply = %+v, %v", reply, err)
	}
}

func TestUnnamedSessionTargetUsesIDAsSelector(t *testing.T) {
	target := sessionTarget{Instance: 0x1234}
	names, err := sessionTargetNames([]sessionTarget{target})
	if err != nil || !slices.Equal(names, []string{"00001234"}) {
		t.Fatalf("sessionTargetNames() = %q, %v", names, err)
	}
}

func TestInlineControlPayloads(t *testing.T) {
	const frame = `{"type":"attached","cols":80,"host_info":{"Hostname":"node-07"},"ssh_server_ip":"10.0.0.12"}`
	var input bytes.Buffer
	if err := ssh.WriteControlFrame(&input, []byte(frame), maxControlMessage); err != nil {
		t.Fatal(err)
	}
	m, err := readMessage(&input)
	if err != nil {
		t.Fatal(err)
	}
	if m.Cols != 80 || m.Host == nil || m.Host.SSHServer != "10.0.0.12" || m.AdvertisedHost().Hostname != "node-07" {
		t.Fatalf("incorrect control payloads: %+v", m)
	}
	var out bytes.Buffer
	if err := writeMessage(&out, m); err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := readControlJSON(&out, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 4 || fields["cols"] != float64(80) || fields["ssh_server_ip"] != "10.0.0.12" || fields["host_info"] == nil {
		t.Fatalf("expected flat control fields, got %v", fields)
	}
	out.Reset()
	if err := writeMessage(&out, message{Type: "bye"}); err != nil {
		t.Fatal(err)
	}
	var bye map[string]any
	if err := readControlJSON(&out, &bye); err != nil || len(bye) != 1 || bye["type"] != "bye" {
		t.Fatalf("unexpected bye payload: %v, %v", bye, err)
	}
}

func TestReleaseCompatibilityAtControlBoundary(t *testing.T) {
	for _, tc := range []struct {
		local, peer string
		backward    bool
		want        bool
	}{
		{"1.2.3", "1.2.3", false, true},
		{"1.2.3", "1.2.4", false, true},
		{"1.2.4", "1.2.3", false, false},
		{"1.2.4", "1.2.3", true, true},
		{"1.2.3", "1.10.0", false, true},
		{"1.10.0", "1.2.3", false, false},
		{"dev", "1.2.3", true, false},
	} {
		t.Run(tc.local+"_accepts_"+tc.peer, func(t *testing.T) {
			if got := compatibleReleaseVersions(tc.local, tc.peer, tc.backward); got != tc.want {
				t.Fatalf("compatibleReleaseVersions(%q, %q, %v) = %v, want %v", tc.local, tc.peer, tc.backward, got, tc.want)
			}
		})
	}
}
