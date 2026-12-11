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

	"github.com/jay-waves/sshore/internal/shell"
)

func openNativeShell(ctx context.Context, ref string, id TaskID) (net.Conn, TaskID, error) {
	record, err := existingDaemonRecord()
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
	conn, err := dialDaemonStream(ctx, record.daemonEndpoint, time.Now().Add(5*time.Second), dataNative, id.String())
	return conn, id, err
}

func readDaemonRecord(path string) (daemonRecord, error) {
	var r daemonRecord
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
		r.Version == "" || !validOpaqueUID(r.UID) {
		return r, fmt.Errorf("invalid daemon record: %s", path)
	}
	return r, nil
}

// Authenticate before sending any shell commands. Each exchange is bounded;
// callers clear the deadline only when they take ownership of the connection.
func dialLocalSessionContext(ctx context.Context, endpoint daemonEndpoint, uid string, deadline time.Time) (net.Conn, error) {
	return dialDaemonStream(ctx, endpoint, deadline, dataTask, uid)
}
func dialDaemonStream(ctx context.Context, r daemonEndpoint, deadline time.Time, kind daemonDataKind, input any) (net.Conn, error) {
	if !validDaemonDataAddress(r.DataAddress) {
		return nil, fmt.Errorf("invalid daemon data endpoint")
	}
	if err := checkPeerVersion(r.Version, "local shell"); err != nil {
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

func (r daemonRecord) identity() string { return r.UID }

func retentionLocalShell(id TaskID, m message) error {
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	c, _, err := openNativeShell(ctx, "", id)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(requestTimeout))
	return requestShellRetention(c, m)
}

func runLocalShell(tasks *daemonTasks, req localDaemonRequest, ready func(sessionTarget) error) error {
	// Register before publishing readiness. Attachments do not own the shell.
	var parent *shellTask
	if req.Parent != 0 {
		parent, _ = tasks.lookupNumber(req.Parent).(*shellTask)
	}
	s, err := tasks.newShellWithWSL(req.Name, req.Directory, req.Env, parent, false, req.WSLDistribution)
	if err != nil {
		return err
	}
	defer s.session.Close()
	if err := ready(s.target()); err != nil {
		return err
	}
	<-s.session.Done()
	return nil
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

type shellStartup struct {
	Target sessionTarget
	Error  string
}

type hostedShellRequest struct {
	Directory, Name string
	Env             []string
	parent          *shellTask
}

func createHostedShell(ctx context.Context, executable, name, cwd string, env []string) (shellSetup, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	record, err := ensureLocalDaemonContext(ctx, executable)
	if err != nil {
		return shellSetup{}, err
	}
	req := hostedShellRequest{Directory: cwd, Name: name, Env: env}
	var target sessionTarget
	if err := callDaemon(ctx, record.daemonEndpoint, "Shell.Create", req, &target); err != nil {
		return shellSetup{}, err
	}
	return shellSetup{Daemon: record.daemonEndpoint, Target: target}, nil
}

func startLocalSessionContext(ctx context.Context, o options) (shellSetup, error) {
	if err := ctx.Err(); err != nil {
		return shellSetup{}, err
	}
	name := o.session
	var empty shellSetup
	if isShortTaskID(name) {
		name = ""
	}
	var err error
	dir := o.sshDirectory
	if dir == "" {
		dir, err = os.Getwd()
		if err != nil {
			return empty, err
		}
	}
	dir, err = shell.ResolveStartupDirectory(dir, o.startupDirectory)
	if err != nil {
		return empty, err
	}
	env := o.environment
	if env == nil {
		env = os.Environ()
	}

	c, endpoint, err := openLocalDaemonContext(ctx, localDaemonRequest{Name: name, Directory: dir, Env: env, Parent: localParentIDFromEnvironment(), WSLDistribution: o.wslDistribution})
	if err != nil {
		return empty, err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	var reply shellStartup
	if err = readControlJSON(c, &reply); err != nil {
		return empty, err
	}
	if reply.Error != "" {
		return empty, fmt.Errorf("start local shell: %s", reply.Error)
	}
	if reply.Target.Instance == 0 || validOptionalSession(reply.Target.Name) != nil {
		return empty, fmt.Errorf("invalid local shell startup response")
	}
	if err = writeControlJSON(c, "ready"); err != nil {
		return empty, err
	}
	return shellSetup{Daemon: endpoint, Target: reply.Target}, nil
}
