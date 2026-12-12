package main

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/tmux"
)

// Resolve the target against the same daemon that will accept the connection.
func resolveHostedShell(name, instance string) (shellSetup, error) {
	if name != "" {
		if err := validSession(name); err != nil {
			return shellSetup{}, err
		}
	} else if instance == "" {
		return shellSetup{}, fmt.Errorf("missing shell ID")
	}
	_, record, err := accountState(time.Second)
	if err != nil {
		return shellSetup{}, err
	}
	rows, err := (taskQuery{Kind: "hosted", Ref: name, UID: taskNumber(instance)}).readLive(record)
	if err != nil || len(rows) == 0 {
		return shellSetup{}, err
	}
	row := rows[0]
	return shellSetup{
		Daemon: record.daemonEndpoint,
		Target: sessionTarget{Instance: row.Ref.ID, Name: row.Name, Hosted: true},
	}, nil
}

func prepareHostedShell(name, mode, instance, directory string) (shellSetup, error) {
	if mode == "attach" {
		setup, err := resolveHostedShell(name, instance)
		if err != nil {
			return shellSetup{}, err
		}
		if setup.Target.Instance == 0 {
			return shellSetup{}, fmt.Errorf("shell %s does not exist; check known IDs with ssho pslist", cmp.Or(name, instance))
		}
		return setup, nil
	}
	if isShortTaskID(name) {
		name = ""
	}
	executable, err := os.Executable()
	if err != nil {
		return shellSetup{}, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return shellSetup{}, err
	}
	cwd, err = tmux.ResolveStartupDirectory(cwd, directory)
	if err != nil {
		return shellSetup{}, err
	}
	return createHostedShell(context.Background(), executable, name, cwd, os.Environ())
}

func reportHostedShell(out io.Writer, setup shellSetup) error {
	var serverIP string
	if fields := strings.Fields(os.Getenv("SSH_CONNECTION")); len(fields) == 4 {
		if addr, err := netip.ParseAddr(fields[2]); err == nil {
			serverIP = addr.Unmap().String()
		}
	}
	if err := writeMessage(out, message{Type: "setup_ready", Host: &hostAnnouncement{Info: localHostPlatform(), SSHServer: serverIP}, Setup: &setup}); err != nil {
		return err
	}
	if rows, err := readHostedShells(); err == nil {
		_ = json.MarshalWrite(out, rows)
	}
	return nil
}

func retentionHostedShell(m message) error {
	current := currentShell()
	if !current.Hosted {
		return fmt.Errorf("run this command inside an ssho shell")
	}
	c, err := dialHostedTask(context.Background(), current.instance(), requestTimeout)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(requestTimeout))
	return requestShellRetention(c, m)
}

func chooseDetachedHostedShell(stream io.ReadWriter) (sessionTarget, error) {
	rows, err := queryRegisteredTasks(taskQuery{Kind: "hosted", Detached: true})
	if err != nil {
		return sessionTarget{}, err
	}
	targets, err := attachmentChoices(rows)
	if err != nil {
		return sessionTarget{}, err
	}
	switch len(targets) {
	case 0:
		return sessionTarget{}, fmt.Errorf("no detached shells; use ssho shell HOST to create one")
	case 1:
		return targets[0], nil
	}
	if err := writeMessage(stream, message{Type: "session_choice", ProtocolVersion: protocolVersion, Targets: targets}); err != nil {
		return sessionTarget{}, err
	}
	reply, err := readMessage(stream)
	if err != nil {
		return sessionTarget{}, err
	}
	if reply.Type == "session_select" {
		for _, shell := range targets {
			if reply.Name == cmp.Or(shell.Name, shell.Instance.String()) {
				return shell, nil
			}
		}
	}
	return sessionTarget{}, fmt.Errorf("invalid shell selection")
}

func serveRemoteShell(stream io.ReadWriter, req remoteServiceRequest) (_ shellSetup, result error) {
	mode, name, instance := req.Mode, req.Name, req.Instance.String()
	if mode != "new" && mode != "attach" {
		return shellSetup{}, fmt.Errorf("invalid remote service")
	}
	if mode == "attach" && name == "" {
		name = instance
	}
	if name != "" {
		if err := validSession(name); err != nil {
			return shellSetup{}, err
		}
	}
	// Fatal setup replies are framed; no human text ever enters IPC stdout.
	defer func() {
		if result != nil {
			_ = writeMessage(stream, message{Type: "fatal", ProtocolVersion: protocolVersion, Error: result.Error()})
		}
	}()
	if mode == "attach" && name == "" {
		selected, err := chooseDetachedHostedShell(stream)
		if err != nil {
			return shellSetup{}, err
		}
		name = selected.Instance.String()
	}
	setup, err := prepareHostedShell(name, mode, instance, req.Directory)
	if err != nil {
		return shellSetup{}, err
	}
	return setup, reportHostedShell(stream, setup)
}

func dialHostedTask(ctx context.Context, id TaskID, timeout time.Duration) (net.Conn, error) {
	r, err := existingDaemonRecord()
	if err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, fmt.Errorf("invalid task ID")
	}
	return dialLocalSessionContext(ctx, r.daemonEndpoint, id.String(), time.Now().Add(timeout))
}
