package main

import (
	"cmp"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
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
type resourceHop = ResourceHop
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

const (
	daemonHeartbeatInterval = HeartbeatInterval
	daemonHeartbeatTimeout  = HeartbeatTimeout
	maxControlMessage       = 64*1024 + 4096
)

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

func approvalResponseError(m message) error {
	if m.Error != "" {
		return fmt.Errorf("%s", m.Error)
	}
	return fmt.Errorf("approval cancelled or unexpected response: %s", m.Type)
}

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

// Check the running process, not just the executable currently on disk.
func checkPeerVersion(peer, role string) error {
	return checkVersionCompatibility(version, peer, role)
}

func checkVersionCompatibility(local, peer, role string) error {
	if compatibleReleaseVersions(local, peer, backwardCompatible == "true") {
		return nil
	}
	if peer == "" {
		peer = "unknown"
	}
	hint := "install or upgrade ssho on the remote host with ssh/scp, then retry"
	if role == "local daemon" {
		hint = "stop the local ssho daemon with `ssho kill --all`, then retry"
	}
	return fmt.Errorf("ssho versions are incompatible: this process=%s, %s=%q (this version does not support older versions); %s", local, role, peer, hint)
}

func compatibleReleaseVersions(local, peer string, backwardCompatible bool) bool {
	localParts, localOK := releaseVersionParts(local)
	peerParts, peerOK := releaseVersionParts(peer)
	if !localOK || !peerOK {
		return false
	}
	for i := range localParts {
		if len(localParts[i]) < len(peerParts[i]) || len(localParts[i]) == len(peerParts[i]) && localParts[i] < peerParts[i] {
			return true
		}
		if len(localParts[i]) > len(peerParts[i]) || len(localParts[i]) == len(peerParts[i]) && localParts[i] > peerParts[i] {
			return backwardCompatible
		}
	}
	return true
}

func validReleaseVersion(version string) bool {
	_, ok := releaseVersionParts(version)
	return ok
}

func releaseVersionParts(version string) ([3]string, bool) {
	major, rest, ok := strings.Cut(version, ".")
	if !ok {
		return [3]string{}, false
	}
	minor, patch, ok := strings.Cut(rest, ".")
	if !ok {
		return [3]string{}, false
	}
	parts := [3]string{major, minor, patch}
	for _, part := range parts {
		if part == "" || len(part) > 1 && part[0] == '0' {
			return [3]string{}, false
		}
		for _, c := range part {
			if c < '0' || c > '9' {
				return [3]string{}, false
			}
		}
	}
	return parts, true
}

func peerError(m message, role string) error {
	if m.Type == "fatal" || m.Type == "error" {
		if m.SoftwareVersion != "" {
			if err := checkPeerVersion(m.SoftwareVersion, role); err != nil {
				return err
			}
		}
		return errors.New(m.Error)
	}
	return checkPeerVersion(m.SoftwareVersion, role)
}

type attachmentControl interface {
	io.ReadWriteCloser
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}

const (
	HeartbeatInterval = 20 * time.Second
	HeartbeatTimeout  = 75 * time.Second
)

type DaemonEndpoint struct {
	ControlAddress, DataAddress, Token, Version string
}

type HostInfo struct {
	User, Address, Port string `json:",omitempty"`
	OS, Arch, Hostname  string `json:",omitempty"`
}

type Operation struct {
	Kind      string `json:"kind"`
	Name      string `json:"name,omitempty"`
	ReadOnly  bool   `json:"read_only,omitempty"`
	Path      string `json:"path,omitempty"`
	LocalHint string `json:"local_hint,omitempty"`
	Protocol  string `json:"protocol,omitempty"`
	VirtualIP string `json:"virtual_ip,omitempty"`
	WorkerID  string `json:"worker_id,omitempty"`
}

type PeerTask struct {
	AccountID string `json:"account_id"`
	UID       TaskID `json:"uid"`
	Version   string `json:"version"`
	Kind      string `json:"kind"`
	Name      string `json:"name,omitempty"`
	Detail    string `json:"detail"`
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

type ResourceHop struct {
	Parent TaskID
	Token  string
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
	ResourceRoute    []ResourceHop       `json:"resource_route,omitempty"`
	Peer             *PeerTask           `json:"peer,omitempty"`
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
	CanApprove       bool                `json:"can_approve,omitzero"`
	ApprovalID       string              `json:"approval_id,omitempty"`
	Directory        string              `json:"directory,omitempty"`
	Targets          []SessionTarget     `json:"targets,omitempty"`
	SoftwareVersion  string              `json:"software_version,omitempty"`
	Operations       []Operation         `json:"operations,omitempty"`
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
