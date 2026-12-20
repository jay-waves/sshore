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
func resolveHostedShell(ref, instance string) (shellSetup, error) {
	if ref != "" && taskIDOperand(ref) == "" {
		return shellSetup{}, usage("attach expects a task ID")
	}
	_, record, err := accountState(time.Second)
	if err != nil {
		return shellSetup{}, err
	}
	query := taskQuery{Kind: "hosted", Ref: ref, UID: taskNumber(instance)}
	query.Recent = ref == "" && instance == ""
	rows, err := query.readLive(record)
	if err == nil && query.Recent && len(rows) == 0 {
		return shellSetup{}, fmt.Errorf("no detached shells; use ssho shell HOST to create one")
	}
	if err != nil || len(rows) == 0 {
		return shellSetup{}, err
	}
	row := rows[0]
	return shellSetup{
		Daemon: record.daemonEndpoint,
		Target: sessionTarget{Instance: row.Ref.ID, Hosted: true},
	}, nil
}

func prepareHostedShell(ref, mode, instance, directory string) (shellSetup, error) {
	if mode == "attach" {
		setup, err := resolveHostedShell(ref, instance)
		if err != nil {
			return shellSetup{}, err
		}
		if setup.Target.Instance == 0 {
			return shellSetup{}, fmt.Errorf("shell %s does not exist; check known IDs with ssho pslist", cmp.Or(ref, instance))
		}
		return setup, nil
	}
	if ref != "" {
		return shellSetup{}, usage("new shells do not accept a task reference")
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
	return createHostedShell(context.Background(), executable, cwd)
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

func serveRemoteShell(stream io.ReadWriter, req remoteServiceRequest) (_ shellSetup, result error) {
	mode, ref, instance := req.Mode, req.Ref, req.Instance.String()
	if mode != "new" && mode != "attach" {
		return shellSetup{}, fmt.Errorf("invalid remote service")
	}
	if mode == "attach" && ref == "" {
		ref = instance
	}
	if mode == "new" && ref != "" {
		return shellSetup{}, usage("new shells do not accept a task reference")
	}
	// Fatal setup replies are framed; no human text ever enters IPC stdout.
	defer func() {
		if result != nil {
			_ = writeMessage(stream, message{Type: "fatal", ProtocolVersion: protocolVersion, Error: result.Error()})
		}
	}()
	setup, err := prepareHostedShell(ref, mode, instance, req.Directory)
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
