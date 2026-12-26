package main

import (
	"bytes"
	"testing"

	"github.com/jay-waves/sshore/internal/ssh"
)

func TestSetupReadyNeedsNoMode(t *testing.T) {
	var wire bytes.Buffer
	if err := writeControlJSON(&wire, setupReady{Header: Header{Type: "setup_ready"}, Setup: &ShellSetup{}}); err != nil {
		t.Fatal(err)
	}
	reply, err := negotiateSetup(&wire)
	if err != nil || reply.Setup == nil {
		t.Fatalf("setup reply = %+v, %v", reply, err)
	}
}

func TestInlineControlPayloads(t *testing.T) {
	const frame = `{"type":"setup_ready","host_info":{"Hostname":"node-07"},"ssh_server_ip":"10.0.0.12"}`
	var input bytes.Buffer
	if err := ssh.WriteControlFrame(&input, []byte(frame), maxControlMessage); err != nil {
		t.Fatal(err)
	}
	m, err := receive[setupReady](&input)
	if err != nil {
		t.Fatal(err)
	}
	if m.Type != "setup_ready" || m.Host == nil || m.Host.SSHServer != "10.0.0.12" || m.AdvertisedHost().Hostname != "node-07" {
		t.Fatalf("incorrect control payloads: %+v", m)
	}
	var out bytes.Buffer
	if err := writeControlJSON(&out, m); err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := readControlJSON(&out, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 3 || fields["type"] != "setup_ready" || fields["ssh_server_ip"] != "10.0.0.12" || fields["host_info"] == nil {
		t.Fatalf("expected flat control fields, got %v", fields)
	}
	out.Reset()
	if err := writeControlJSON(&out, Header{Type: "bye"}); err != nil {
		t.Fatal(err)
	}
	var bye map[string]any
	if err := readControlJSON(&out, &bye); err != nil || len(bye) != 1 || bye["type"] != "bye" {
		t.Fatalf("unexpected bye payload: %v, %v", bye, err)
	}
}

func TestProtocolCompatibility(t *testing.T) {
	for _, peer := range []uint32{0, protocolVersion, protocolVersion + 1} {
		if err := checkPeerProtocol(peer, "peer"); (err == nil) != (peer == protocolVersion) {
			t.Errorf("peer %d: %v", peer, err)
		}
	}
}
