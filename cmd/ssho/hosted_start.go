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

	"github.com/jay-waves/sshore/internal/sys"
)

// Resolve the target against the same daemon that will accept the connection.
func resolveHostedShell(ref string, instance TaskID) (ShellSetup, error) {
	if ref != "" && taskIDOperand(ref) == "" {
		return ShellSetup{}, usage("attach expects a task ID")
	}
	_, record, err := accountState(time.Second)
	if err != nil {
		return ShellSetup{}, err
	}
	query := taskQuery{Kind: "hosted", Ref: ref, UID: instance}
	query.Recent = ref == "" && instance == 0
	rows, err := query.readLive(record)
	if err == nil && query.Recent && len(rows) == 0 {
		return ShellSetup{}, fmt.Errorf("no detached shells; use ssho shell HOST to create one")
	}
	if err != nil || len(rows) == 0 {
		return ShellSetup{}, err
	}
	row := rows[0]
	return ShellSetup{
		Daemon:   record.DaemonEndpoint,
		Instance: row.Ref.ID,
	}, nil
}

func prepareHostedShell(ref, mode string, instance TaskID, directory string) (ShellSetup, error) {
	if mode == "attach" {
		setup, err := resolveHostedShell(ref, instance)
		if err != nil {
			return ShellSetup{}, err
		}
		if setup.Instance == 0 {
			return ShellSetup{}, fmt.Errorf("shell %s does not exist; check known IDs with ssho pslist", cmp.Or(ref, instance.String()))
		}
		return setup, nil
	}
	if ref != "" {
		return ShellSetup{}, usage("new shells do not accept a task reference")
	}
	executable, err := os.Executable()
	if err != nil {
		return ShellSetup{}, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return ShellSetup{}, err
	}
	cwd, err = sys.ResolveStartupDirectory(cwd, directory)
	if err != nil {
		return ShellSetup{}, err
	}
	return createShell(context.Background(), shellCreateRequest{Directory: cwd, Env: os.Environ(), Hosted: true}, executable)
}

func reportHostedShell(out io.Writer, setup ShellSetup) error {
	var serverIP string
	if fields := strings.Fields(os.Getenv("SSH_CONNECTION")); len(fields) == 4 {
		if addr, err := netip.ParseAddr(fields[2]); err == nil {
			serverIP = addr.Unmap().String()
		}
	}
	if err := writeControlJSON(out, setupReady{Header: Header{Type: "setup_ready"}, Host: &HostAnnouncement{Info: localHostPlatform(), SSHServer: serverIP}, Setup: &setup}); err != nil {
		return err
	}
	if rows, err := readHostedShells(); err == nil {
		_ = json.MarshalWrite(out, rows)
	}
	return nil
}

func serveRemoteShell(stream io.ReadWriter, req dialRequest) (result error) {
	mode, ref, instance := req.Mode, req.Ref, req.Instance
	if mode != "new" && mode != "attach" {
		return fmt.Errorf("invalid remote service")
	}
	if mode == "attach" && ref == "" {
		ref = instance.String()
	}
	if mode == "new" && ref != "" {
		return usage("new shells do not accept a task reference")
	}
	// Fatal setup replies are framed; no human text ever enters IPC stdout.
	defer func() {
		if result != nil {
			_ = writeControlJSON(stream, Header{Type: "fatal", ProtocolVersion: protocolVersion, Error: result.Error()})
		}
	}()
	setup, err := prepareHostedShell(ref, mode, instance, req.Directory)
	if err != nil {
		return err
	}
	return reportHostedShell(stream, setup)
}

func dialHostedTask(ctx context.Context, id TaskID, timeout time.Duration) (net.Conn, error) {
	r, err := existingDaemon()
	if err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, fmt.Errorf("invalid task ID")
	}
	return dialLocalSessionContext(ctx, r.DaemonEndpoint, id, time.Now().Add(timeout))
}
