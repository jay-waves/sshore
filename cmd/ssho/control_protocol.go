package main

import (
	json "encoding/json/v2"
	"fmt"
	"io"
	"time"

	"github.com/jay-waves/sshore/internal/ssh"
)

const requestTimeout = 10 * time.Second

const maxControlMessage = 64*1024 + 4096

func writeControlJSON(w io.Writer, value any) error {
	return writeControlJSONLimit(w, value, maxControlMessage)
}

func writeControlJSONLimit(w io.Writer, value any, limit int) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return ssh.WriteControlFrame(w, body, limit)
}

func readMessage(r io.Reader) (Header, error) { return receive[Header](r) }

func receive[Message any](r io.Reader) (Message, error) {
	var v Message
	err := readControlJSON(r, &v)
	return v, err
}

func readControlJSON(r io.Reader, target any, opts ...json.Options) error {
	return readControlJSONLimit(r, target, maxControlMessage, opts...)
}

func readControlJSONLimit(r io.Reader, target any, limit int, opts ...json.Options) error {
	body, err := ssh.ReadControlFrame(r, limit)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, target, opts...)
}

func writeFull(w io.Writer, b []byte) error { return ssh.WriteFull(w, b) }

const protocolVersion = ssh.ControlProtocolVersion

func checkPeerProtocol(peer uint32, role string) error {
	if peer == protocolVersion {
		return nil
	}
	hint := "install compatible ssho builds on both ends"
	if role == "local daemon" {
		hint = "stop the old daemon with its own ssho binary before upgrading"
	}
	return fmt.Errorf("incompatible ssho protocol (local %d, %s %d); %s", protocolVersion, role, peer, hint)
}

type DaemonEndpoint struct {
	ControlAddress, DataAddress, Token string
	ProtocolVersion                    uint32
}

type HostInfo struct {
	User, Address, Port string `json:",omitempty"`
	OS, Arch, Hostname  string `json:",omitempty"`
	Uptime              string `json:",omitempty"`
}

type PeerTask struct {
	ReadOnly        bool   `json:"read_only,omitempty"`
	AccountID       string `json:"account_id"`
	UID             TaskID `json:"uid"`
	ProtocolVersion uint32 `json:"protocol_version"`
	Kind            string `json:"kind"`
	Detail          string `json:"detail"`
}

type Header struct {
	Type            string `json:"type"`
	ProtocolVersion uint32 `json:"protocol_version,omitzero"`
	Error           string `json:"error,omitempty"`
}

type activityReady struct {
	Header
	Heartbeat bool
}
