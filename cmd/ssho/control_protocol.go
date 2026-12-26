package main

import (
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/jay-waves/sshore/internal/ssh"
)

const requestTimeout = 10 * time.Second

func validateShellTargets(targets []Shell) error {
	if len(targets) > 128 {
		return fmt.Errorf("too many session targets")
	}
	for i, target := range targets {
		if target.Instance == 0 ||
			slices.ContainsFunc(targets[:i], func(other Shell) bool { return other.Instance == target.Instance }) {
			return fmt.Errorf("invalid session target")
		}
	}
	return nil
}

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

// Mixed streams dispatch on the header before decoding the operation's fields.
func readMessage(r io.Reader) (Header, error) {
	body, err := ssh.ReadControlFrame(r, maxControlMessage)
	if err != nil {
		return Header{}, err
	}
	h := Header{raw: body}
	if err := json.Unmarshal(body, &h); err != nil {
		return Header{}, err
	}
	if h.Type == "" {
		return Header{}, errors.New("missing control type")
	}
	return h, nil
}

func (h Header) decode(dst any) error { return json.Unmarshal(h.raw, dst) }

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

func streamMessage(s attachmentControl, m any) error {
	_ = s.SetWriteDeadline(time.Now().Add(5 * time.Second))
	err := writeControlJSON(s, m)
	_ = s.SetWriteDeadline(time.Time{})
	return err
}

func writeAttachmentMessage(p *sessionAttachment, m any) error {
	return p.WriteControl(func(w io.Writer) error {
		if control, ok := w.(interface{ SetWriteDeadline(time.Time) error }); ok {
			_ = control.SetWriteDeadline(time.Now().Add(5 * time.Second))
			defer control.SetWriteDeadline(time.Time{})
		}
		return writeControlJSON(w, m)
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

func negotiateSetup(stream io.Reader) (setupReady, error) {
	m, err := receive[setupReady](stream)
	if err != nil {
		return setupReady{}, fmt.Errorf("remote setup failed: %w", err)
	}
	if m.Type == "setup_ready" {
		return m, nil
	}
	if err := peerError(m.Header, "remote"); err != nil {
		return setupReady{}, err
	}
	return setupReady{}, fmt.Errorf("unexpected setup response: %s", m.Type)
}

func peerError(m Header, role string) error {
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

type ShellSetup struct {
	Daemon   DaemonEndpoint `json:"daemon"`
	Instance TaskID         `json:"instance"`
}

type HostAnnouncement struct {
	Info      HostInfo `json:"host_info,omitzero"`
	SSHServer string   `json:"ssh_server_ip,omitempty"`
}

type ShellSwitchRequest struct {
	Directory                         string
	Environment                       []string
	Command, StartupDirectory         string
	Instance                          TaskID
	Argv                              []string
	Pin, NoLogin, NoProfile, NoEscape bool
}

type Header struct {
	Type            string `json:"type"`
	ProtocolVersion uint32 `json:"protocol_version,omitzero"`
	Error           string `json:"error,omitempty"`
	Reason          string `json:"reason,omitempty"`
	raw             []byte
}

func requestHeader(kind string) Header { return Header{Type: kind, ProtocolVersion: protocolVersion} }

type setupReady struct {
	Header
	Host  *HostAnnouncement `json:",embed"`
	Setup *ShellSetup       `json:"setup,omitempty"`
}

type activityReady struct {
	Header
	Heartbeat bool
}
type terminalOffer struct {
	Header
	Compression, Token string
}
type treeHold struct {
	Header
	TreeKey string
}
type shellOwner struct {
	Header
	Instance TaskID
}
type routeRequest struct {
	Header
	Switch *ShellSwitchRequest
}
type routeConfirmation struct {
	Error               string
	Token, HandoffToken string
	Instance            TaskID
}
type routeOffer struct {
	Header
	Token, HandoffToken, Command         string
	Instance                             TaskID
	Hosted                               bool
	NoEscape, NoLogin, NoProfile, Pinned bool
	Argv                                 []string
}

type attachRequest struct {
	Header
	Options                      attachOptions
	Token, SourceHost, MachineID string
	Instance                     TaskID
	Heartbeat                    bool
}

type shellReady struct {
	Header
	Session            Shell
	MachineID, TreeKey string
	Program            bool
}

type pinRequest struct {
	Instance TaskID
	TTL      time.Duration
}

type detachRequest struct {
	Header
	Switch   bool
	TTLNanos int64
}
type detachNoticeFrame struct {
	Header
	PinUntil time.Time
}
type inputBarrier struct {
	Header
	TerminalOffset uint64
}
type resizeTerminal struct {
	Header
	Size ptySize
}
type startChild struct {
	Header
	Pin bool
}

type shellExit struct {
	Header
	Code                             int
	TerminalOffset                   uint64
	OutputIncomplete, DaemonShutdown bool
	Children                         []Shell
}

type targetQuery struct {
	Current                     TaskID
	Ref                         string
	List, Parent, NativeTargets bool
}

type targetReply struct {
	Directory string
	Targets   []Shell
}

type consoleQuery struct {
	Current TaskID
	Name    string
	Cols    uint16
	Color   bool
}

func (m *setupReady) AdvertisedHost() HostInfo {
	if m.Host == nil {
		return HostInfo{}
	}
	return m.Host.Info
}
