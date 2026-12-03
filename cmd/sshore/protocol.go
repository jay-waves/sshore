package main

import (
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/release"
	"github.com/jay-waves/sshore/internal/ssh"
)

// Control metadata uses bounded frames. Approved file streams switch to
// SFTP after their metadata handshake.

const requestTimeout = 10 * time.Second

type sessionTarget struct {
	Name     string `json:"name"`
	Instance string `json:"instance"`
	Hosted   bool   `json:"hosted,omitzero"`
}

type shellSetup struct {
	Daemon daemonEndpoint `json:"daemon"`
	Target sessionTarget  `json:"target"`
}

// Control metadata uses JSON; terminal bytes remain binary.
type retainedShell struct {
	Host, Instance, Name string
	PinUntil             time.Time
}

type resourceHop struct {
	Parent string
	Token  string
}

type terminalDisplay struct {
	Cols  uint16 `json:"cols,omitzero"`
	Rows  uint16 `json:"rows,omitzero"`
	Color bool   `json:"color,omitzero"`
	Term  string `json:"term,omitempty"`
}

type hostAnnouncement struct {
	Info      hostInfo `json:"host_info,omitzero"`
	SSHServer string   `json:"ssh_server_ip,omitempty"`
}

type message struct {
	terminalDisplay  `json:",embed"`
	Host             *hostAnnouncement   `json:",embed"`
	ResourceRoute    []resourceHop       `json:"resource_route,omitempty"`
	NativeTargets    bool                `json:"native_targets,omitzero"`
	RetainedShells   []retainedShell     `json:"retained_shells,omitempty"`
	Owner            string              `json:"owner,omitempty"`
	TreeKey          string              `json:"tree_key,omitempty"`
	TTLNanos         int64               `json:"ttl_nanos,omitzero"`
	PinUntil         time.Time           `json:"pin_until,omitzero"`
	TerminalOffset   uint64              `json:"terminal_offset,omitzero"`
	OutputIncomplete bool                `json:"output_incomplete,omitzero"`
	DaemonShutdown   bool                `json:"daemon_shutdown,omitzero"`
	Reason           string              `json:"reason,omitempty"`
	Switch           *shellSwitchRequest `json:"switch,omitempty"`
	Hosted           bool                `json:"hosted,omitzero"`
	NoEscape         bool                `json:"no_escape,omitzero"`
	SourceHost       string              `json:"source_host,omitempty"`
	SourceAccount    string              `json:"source_account,omitempty"`
	SourceRoute      []accountLocation   `json:"source_route,omitempty"`
	Location         *shellLocation      `json:"location,omitempty"`
	MachineID        string              `json:"machine_id,omitempty"`
	Pinned           bool                `json:"pinned,omitzero"`
	Heartbeat        bool                `json:"heartbeat,omitzero"`
	Setup            *shellSetup         `json:"setup,omitempty"`
	Instance         string              `json:"instance,omitempty"`
	Token            string              `json:"token,omitempty"`
	Compression      string              `json:"compression,omitempty"`
	HandoffToken     string              `json:"handoff_token,omitempty"`
	CanApprove       bool                `json:"can_approve,omitzero"`
	ApprovalID       string              `json:"approval_id,omitempty"`
	Directory        string              `json:"directory,omitempty"`
	HomeDirectory    string              `json:"home_directory,omitempty"`
	WindowsPaths     bool                `json:"windows_paths,omitzero"`
	Targets          []sessionTarget     `json:"targets,omitempty"`
	SoftwareVersion  string              `json:"software_version,omitempty"`
	Operations       []operation         `json:"operations,omitempty"`
	Action           string              `json:"action,omitempty"`
	Type             string              `json:"type"`
	Argv             []string            `json:"argv,omitempty"`
	NoProfile        bool                `json:"no_profile,omitzero"`
	NoLogin          bool                `json:"no_login,omitzero"`
	PID              int                 `json:"pid,omitzero"`
	Name             string              `json:"name,omitempty"`
	FileName         string              `json:"file_name,omitempty"`
	Shell            string              `json:"shell,omitempty"`
	Program          bool                `json:"program,omitzero"`
	Size             int64               `json:"size,omitzero"`
	Output           string              `json:"output,omitempty"`
	Error            string              `json:"error,omitempty"`
	Code             int                 `json:"code,omitzero"`
}

func (m *message) advertisedHost() hostInfo {
	if m.Host == nil {
		return hostInfo{}
	}
	return m.Host.Info
}

func validateSessionTargets(targets []sessionTarget) error {
	if len(targets) > 128 {
		return fmt.Errorf("too many session targets")
	}
	for i, target := range targets {
		if validSession(target.Name) != nil || !validTaskUID(target.Instance) ||
			slices.ContainsFunc(targets[:i], func(other sessionTarget) bool { return other.Name == target.Name }) {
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
		names = append(names, target.Name)
	}
	return names, nil
}

const maxControlMessage = 64*1024 + 4096

func writeMessage(w io.Writer, m message) error { return writeControlJSON(w, m) }

func writeControlJSON(w io.Writer, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return ssh.WriteControlFrame(w, body, maxControlMessage)
}

func readMessage(r io.Reader) (message, error) {
	var m message
	if err := readControlJSON(r, &m); err != nil {
		return m, err
	}
	switch m.Type {
	case "", "input", "output", "chunk":
		return m, fmt.Errorf("invalid control type")
	}
	return m, nil
}

func readControlJSON(r io.Reader, target any, opts ...json.Options) error {
	body, err := ssh.ReadControlFrame(r, maxControlMessage)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, target, opts...)
}

func writeFull(w io.Writer, b []byte) error { return ssh.WriteFull(w, b) }

func fileResponseError(m message) error {
	if m.Error != "" {
		return fmt.Errorf("%s", m.Error)
	}
	return fmt.Errorf("transfer cancelled or unexpected response: %s", m.Type)
}

func streamMessage(s attachmentControl, m message) error {
	_ = s.SetWriteDeadline(time.Now().Add(5 * time.Second))
	err := writeMessage(s, m)
	_ = s.SetWriteDeadline(time.Time{})
	return err
}

// Check the running process, not just the executable currently on disk.
func checkPeerVersion(peer, role string) error {
	return checkReleaseVersions(version, peer, role)
}

func checkReleaseVersions(local, peer, role string) error {
	if local == peer {
		if release.Valid(local) {
			return nil
		}
	}
	if peer == "" {
		peer = "unknown"
	}
	return fmt.Errorf("sshore version mismatch: this process=%s, %s=%q", local, role, peer)
}

// Prefer a reported release mismatch to the peer's error text. Relays can
// report failures before they have learned the peer's release.
func (m message) peerError(role string) error {
	if (m.Type == "fatal" || m.Type == "error") &&
		(m.SoftwareVersion == "" || m.SoftwareVersion == version) {
		return errors.New(m.Error)
	}
	return checkPeerVersion(m.SoftwareVersion, role)
}

type attachmentControl interface {
	io.ReadWriteCloser
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}

func validateAttach(m message) error {
	if m.Action != "" && m.Action != "existing" {
		return fmt.Errorf("invalid attach action")
	}
	if (m.NoLogin || m.NoProfile || len(m.Argv) != 0) && m.Action != "" {
		return fmt.Errorf("startup options require a new shell")
	}
	if m.Term == "" || len(m.Term) > 128 || strings.ContainsAny(m.Term, "\x00\r\n\x1b") {
		return fmt.Errorf("invalid TERM")
	}
	return nil
}
