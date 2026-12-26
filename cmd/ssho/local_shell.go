package main

import (
	"context"
	"encoding/hex"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"github.com/jay-waves/sshore/internal/sys"
)

func openNativeShell(ctx context.Context, ref string, id TaskID) (net.Conn, TaskID, error) {
	record, err := existingDaemon()
	if err != nil {
		return nil, 0, err
	}
	if id == 0 && ref != "" {
		matches, err := (taskQuery{Kind: "native", Ref: ref}).readLive(record)
		if err != nil {
			return nil, 0, err
		}
		if len(matches) != 0 {
			id = matches[0].Ref.ID
		}
	}
	if id == 0 {
		return nil, 0, os.ErrNotExist
	}
	conn, err := dialDaemonStream(ctx, record.DaemonEndpoint, time.Now().Add(5*time.Second), dataNative, id)
	return conn, id, err
}

func readDaemon(path string) (Daemon, error) {
	var r Daemon
	f, err := openPrivateReadOnly(path)
	if err != nil {
		return r, err
	}
	defer f.Close()
	err = json.UnmarshalRead(io.LimitReader(f, 16*1024), &r)
	if err != nil {
		return r, err
	}
	token, tokenErr := hex.DecodeString(r.Token)
	if !validDaemonControlAddress(r.ControlAddress) || !validDaemonDataAddress(r.DataAddress) || tokenErr != nil || len(token) != 32 ||
		!validOpaqueUID(r.UID) {
		return r, fmt.Errorf("invalid daemon record: %s", path)
	}
	return r, nil
}

// Authenticate before sending any shell commands. Each exchange is bounded;
// callers clear the deadline only when they take ownership of the connection.
func dialLocalSessionContext(ctx context.Context, endpoint DaemonEndpoint, uid TaskID, deadline time.Time) (net.Conn, error) {
	return dialDaemonStream(ctx, endpoint, deadline, dataTask, uid)
}
func dialDaemonStream(ctx context.Context, r DaemonEndpoint, deadline time.Time, kind daemonDataKind, input any) (net.Conn, error) {
	if !validDaemonDataAddress(r.DataAddress) {
		return nil, fmt.Errorf("invalid daemon data endpoint")
	}
	if err := checkPeerProtocol(r.ProtocolVersion, "local shell"); err != nil {
		return nil, err
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, os.ErrDeadlineExceeded
	}
	c, err := (&net.Dialer{Timeout: min(time.Second, remaining)}).DialContext(ctx, "tcp", r.DataAddress)
	if err != nil {
		return nil, fmt.Errorf("local daemon unavailable: %w", err)
	}
	_ = c.SetDeadline(deadline)
	return openDaemonData(ctx, c, r, kind, input)
}

func runLocalCommand(o options) (int, error) {
	if o.hosted {
		if o.command == "attach" {
			return runClient(o)
		}
		return 2, usage("unsupported hosted shell action %s", o.command)
	}
	switch o.command {
	case "sh", "attach":
		return runClient(o)
	default:
		return 2, usage("local %s is not available yet", o.command)
	}
}

type shellCreateRequest struct {
	Directory string
	Env       []string
	Hosted    bool
	Parent    TaskID
}

func createShell(ctx context.Context, req shellCreateRequest, executable ...string) (ShellSetup, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	daemon, err := ensureLocalDaemonContext(ctx, executable...)
	if err != nil {
		return ShellSetup{}, err
	}
	setup := ShellSetup{Daemon: daemon.DaemonEndpoint}
	if err := callDaemon(ctx, setup.Daemon, "Shell.Create", req, &setup.Instance); err != nil {
		return ShellSetup{}, err
	}
	if setup.Instance == 0 {
		return ShellSetup{}, fmt.Errorf("invalid shell startup response")
	}
	return setup, nil
}

func startLocalSessionContext(ctx context.Context, o options) (ShellSetup, error) {
	if err := ctx.Err(); err != nil {
		return ShellSetup{}, err
	}
	var empty ShellSetup
	var err error
	dir := o.sshDirectory
	if dir == "" {
		dir, err = os.Getwd()
		if err != nil {
			return empty, err
		}
	}
	dir, err = sys.ResolveStartupDirectory(dir, o.startupDirectory)
	if err != nil {
		return empty, err
	}
	env := o.environment
	if env == nil {
		env = os.Environ()
	}

	return createShell(ctx, shellCreateRequest{Directory: dir, Env: env, Parent: localParentIDFromEnvironment()})
}
