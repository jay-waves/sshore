package main

import (
	"cmp"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/tmux"
)

// Control metadata uses bounded frames. Mount streams switch to SFTP after
// their metadata handshake.

const requestTimeout = 10 * time.Second

type sessionTarget = SessionTarget
type shellSetup = ShellSetup
type retainedShell = RetainedShell
type terminalDisplay = TerminalDisplay
type hostAnnouncement = HostAnnouncement
type shellSwitchRequest = ShellSwitchRequest
type message = Message

func validateSessionTargets(targets []sessionTarget) error {
	if len(targets) > 128 {
		return fmt.Errorf("too many session targets")
	}
	for i, target := range targets {
		if validOptionalSession(target.Name) != nil || target.Instance == 0 ||
			slices.ContainsFunc(targets[:i], func(other sessionTarget) bool { return other.Instance == target.Instance }) {
			return fmt.Errorf("invalid session target")
		}
	}
	return nil
}

func sessionTargetNames(targets []sessionTarget) ([]string, error) {
	if err := validateSessionTargets(targets); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(targets))
	for _, target := range targets {
		names = append(names, cmp.Or(target.Name, target.Instance.String()))
	}
	return names, nil
}

const maxControlMessage = 64*1024 + 4096

func writeMessage(w io.Writer, m message) error { return writeControlJSON(w, m) }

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

func readMessage(r io.Reader) (message, error) {
	var m message
	if err := readControlJSON(r, &m); err != nil {
		return m, err
	}
	switch m.Type {
	case "", "input", "output", "chunk":
		return m, errors.New("invalid control type")
	}
	return m, nil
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

func streamMessage(s attachmentControl, m message) error {
	_ = s.SetWriteDeadline(time.Now().Add(5 * time.Second))
	err := writeMessage(s, m)
	_ = s.SetWriteDeadline(time.Time{})
	return err
}

func writeAttachmentMessage(p *tmux.Attachment, m message) error {
	return p.WriteControl(func(w io.Writer) error {
		if control, ok := w.(interface{ SetWriteDeadline(time.Time) error }); ok {
			_ = control.SetWriteDeadline(time.Now().Add(5 * time.Second))
			defer control.SetWriteDeadline(time.Time{})
		}
		return writeMessage(w, m)
	})
}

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

func peerError(m message, role string) error {
	if m.Type == "fatal" || m.Type == "error" {
		if m.ProtocolVersion != 0 {
			if err := checkPeerProtocol(m.ProtocolVersion, role); err != nil {
				return err
			}
		}
		return errors.New(m.Error)
	}
	return checkPeerProtocol(m.ProtocolVersion, role)
}

type attachmentControl interface {
	io.ReadWriteCloser
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}

type DaemonEndpoint struct {
	ControlAddress, DataAddress, Token string
	ProtocolVersion                    uint32
}

type HostInfo struct {
	User, Address, Port string `json:",omitempty"`
	OS, Arch, Hostname  string `json:",omitempty"`
}

type PeerTask struct {
	AccountID       string `json:"account_id"`
	UID             TaskID `json:"uid"`
	ProtocolVersion uint32 `json:"protocol_version"`
	Kind            string `json:"kind"`
	Name            string `json:"name,omitempty"`
	Detail          string `json:"detail"`
}

type SessionTarget struct {
	Name     string `json:"name,omitempty"`
	Instance TaskID `json:"instance"`
	Hosted   bool   `json:"hosted,omitzero"`
}

type ShellSetup struct {
	Daemon DaemonEndpoint `json:"daemon"`
	Target SessionTarget  `json:"target"`
}

type RetainedShell struct {
	Host, Name string
	Instance   TaskID
	PinUntil   time.Time
}

type TerminalDisplay struct {
	Cols  uint16 `json:"cols,omitzero"`
	Rows  uint16 `json:"rows,omitzero"`
	Color bool   `json:"color,omitzero"`
	Term  string `json:"term,omitempty"`
}

type HostAnnouncement struct {
	Info      HostInfo `json:"host_info,omitzero"`
	SSHServer string   `json:"ssh_server_ip,omitempty"`
}

type ShellSwitchRequest struct {
	Directory                         string
	Environment                       []string
	Command, Name, StartupDirectory   string
	WSLDistribution                   string `json:",omitempty"`
	Instance                          TaskID
	Argv                              []string
	Pin, NoLogin, NoProfile, NoEscape bool
}

// Message is the shell control protocol.
type Message struct {
	TerminalDisplay  `json:",embed"`
	Host             *HostAnnouncement   `json:",embed"`
	NativeTargets    bool                `json:"native_targets,omitzero"`
	RetainedShells   []RetainedShell     `json:"retained_shells,omitempty"`
	Owner            TaskID              `json:"owner,omitzero"`
	TreeKey          string              `json:"tree_key,omitempty"`
	TTLNanos         int64               `json:"ttl_nanos,omitzero"`
	PinUntil         time.Time           `json:"pin_until,omitzero"`
	TerminalOffset   uint64              `json:"terminal_offset,omitzero"`
	OutputIncomplete bool                `json:"output_incomplete,omitzero"`
	DaemonShutdown   bool                `json:"daemon_shutdown,omitzero"`
	Reason           string              `json:"reason,omitempty"`
	Switch           *ShellSwitchRequest `json:"switch,omitempty"`
	Hosted           bool                `json:"hosted,omitzero"`
	NoEscape         bool                `json:"no_escape,omitzero"`
	SourceHost       string              `json:"source_host,omitempty"`
	MachineID        string              `json:"machine_id,omitempty"`
	Pinned           bool                `json:"pinned,omitzero"`
	Heartbeat        bool                `json:"heartbeat,omitzero"`
	Setup            *ShellSetup         `json:"setup,omitempty"`
	Instance         TaskID              `json:"instance,omitzero"`
	Token            string              `json:"token,omitempty"`
	Compression      string              `json:"compression,omitempty"`
	HandoffToken     string              `json:"handoff_token,omitempty"`
	Directory        string              `json:"directory,omitempty"`
	Targets          []SessionTarget     `json:"targets,omitempty"`
	ProtocolVersion  uint32              `json:"protocol_version,omitzero"`
	Action           string              `json:"action,omitempty"`
	Type             string              `json:"type"`
	Argv             []string            `json:"argv,omitempty"`
	NoProfile        bool                `json:"no_profile,omitzero"`
	NoLogin          bool                `json:"no_login,omitzero"`
	PID              int                 `json:"pid,omitzero"`
	Name             string              `json:"name,omitempty"`
	Shell            string              `json:"shell,omitempty"`
	Program          bool                `json:"program,omitzero"`
	Output           string              `json:"output,omitempty"`
	Error            string              `json:"error,omitempty"`
	Code             int                 `json:"code,omitzero"`
}

func (m *Message) AdvertisedHost() HostInfo {
	if m.Host == nil {
		return HostInfo{}
	}
	return m.Host.Info
}
