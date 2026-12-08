package main

import (
	"bytes"
	json "encoding/json/v2"
	"slices"
	"strings"
	"testing"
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
	m, err := readMessage(strings.NewReader(frame + "\n"))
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
	if err := json.Unmarshal(out.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 4 || fields["cols"] != float64(80) || fields["ssh_server_ip"] != "10.0.0.12" || fields["host_info"] == nil {
		t.Fatalf("expected flat control fields, got %s", out.Bytes())
	}
	out.Reset()
	if err := writeMessage(&out, message{Type: "bye"}); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "{\"type\":\"bye\"}\n" {
		t.Fatalf("empty payloads changed the frame: %s", got)
	}
}
