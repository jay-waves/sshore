package shellproto

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jay-waves/sshore/internal/ipc"
)

const (
	HeartbeatInterval = 20 * time.Second
	HeartbeatTimeout  = 75 * time.Second
)

type TaskID uint32

func (id TaskID) String() string {
	if id == 0 {
		return ""
	}
	return fmt.Sprintf("%08x", uint32(id))
}

type DaemonEndpoint struct {
	Address, Token, Version string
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
	Name     string `json:"name"`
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

func WriteMessage(w io.Writer, message Message) error { return ipc.WriteJSON(w, message) }

func WriteStream(stream ipc.ControlStream, message Message) error {
	return ipc.WriteStream(stream, message)
}

func ReadMessage(r io.Reader) (Message, error) {
	var message Message
	if err := ipc.ReadJSON(r, &message); err != nil {
		return message, err
	}
	switch message.Type {
	case "", "input", "output", "chunk":
		return message, errors.New("invalid control type")
	}
	return message, nil
}

func (m *Message) AdvertisedHost() HostInfo {
	if m.Host == nil {
		return HostInfo{}
	}
	return m.Host.Info
}
