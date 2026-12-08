package main

import (
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/jay-waves/sshore/internal/ipc"
	"github.com/jay-waves/sshore/internal/shellproto"
	"github.com/jay-waves/sshore/internal/ssh"
)

// Control metadata uses bounded frames. Mount streams switch to SFTP after
// their metadata handshake.

const requestTimeout = 10 * time.Second

type sessionTarget = shellproto.SessionTarget
type shellSetup = shellproto.ShellSetup
type retainedShell = shellproto.RetainedShell
type resourceHop = shellproto.ResourceHop
type terminalDisplay = shellproto.TerminalDisplay
type hostAnnouncement = shellproto.HostAnnouncement
type shellSwitchRequest = shellproto.ShellSwitchRequest
type message = shellproto.Message

const (
	daemonHeartbeatInterval = shellproto.HeartbeatInterval
	daemonHeartbeatTimeout  = shellproto.HeartbeatTimeout
)

func validateSessionTargets(targets []sessionTarget) error {
	if len(targets) > 128 {
		return fmt.Errorf("too many session targets")
	}
	for i, target := range targets {
		if validSession(target.Name) != nil || target.Instance == 0 ||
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

const maxControlMessage = ipc.MaxControlMessage

func writeMessage(w io.Writer, m message) error { return shellproto.WriteMessage(w, m) }

func writeControlJSON(w io.Writer, value any) error { return ipc.WriteJSON(w, value) }

func readMessage(r io.Reader) (message, error) {
	return shellproto.ReadMessage(r)
}

func readControlJSON(r io.Reader, target any, opts ...json.Options) error {
	return ipc.ReadJSON(r, target, opts...)
}

func writeFull(w io.Writer, b []byte) error { return ssh.WriteFull(w, b) }

func approvalResponseError(m message) error {
	if m.Error != "" {
		return fmt.Errorf("%s", m.Error)
	}
	return fmt.Errorf("approval cancelled or unexpected response: %s", m.Type)
}

func streamMessage(s attachmentControl, m message) error {
	return shellproto.WriteStream(s, m)
}

// Check the running process, not just the executable currently on disk.
func checkPeerVersion(peer, role string) error {
	return checkVersionCompatibility(version, peer, role)
}

func checkVersionCompatibility(local, peer, role string) error {
	if ipc.CompatibleVersions(local, peer, backwardCompatible == "true") {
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

type attachmentControl = ipc.ControlStream
