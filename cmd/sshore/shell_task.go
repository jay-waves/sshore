package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	"github.com/jay-waves/sshore/internal/pty"
	"github.com/jay-waves/sshore/internal/shell"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/tmux"
)

// shellTask is the daemon endpoint for a terminal session.
type shellTask struct {
	shellRoutes      map[string]*shellRoute
	resourceApproval *resourceApproval
	mu               sync.Mutex // Protect daemon routes, control streams and approvals.
	session          *tmux.Session

	registry    *daemonTasks
	taskID      TaskID
	hosted      bool
	environment []string
}

func (s *shellTask) id() TaskID { return s.taskID }

func (s *shellTask) target() sessionTarget {
	return sessionTarget{Name: s.session.Name(), Instance: s.id(), Hosted: s.hosted}
}

func (s *shellTask) taskName() string { return s.session.Name() }

func (s *shellTask) snapshot() shellView {
	state := s.session.Snapshot()
	view := shellView{Owner: s.registry.taskIDForSessionKey(state.OwnerKey), Pinned: state.Pinned, PinUntil: state.PinUntil,
		Instance: s.id(), Name: state.Name, Hosted: s.hosted, PID: state.PID, Shell: state.Process.Shell,
		Program: state.Process.ProgramLine != "", ProgramLine: state.Process.ProgramLine, State: state.State,
		DetachedAt: state.DetachedAt, Stopping: state.Stopping,
		Directory: state.Directory}
	if state.Active != nil {
		view.SourceHost = state.Active.SourceHost
	}
	return view
}

func (s *shellTask) stopTask() error {
	return s.session.Stop("killed by ssho kill")
}

func (s *shellTask) serveTask(c net.Conn, m message) error {
	var reply message
	switch m.Type {
	case "tree_hold":
		return s.holdTree(c, m)
	case "terminal_open":
		if err := checkPeerVersion(m.SoftwareVersion, "terminal client"); err != nil {
			return err
		}
		return s.session.OfferTerminal(c, m.Compression, version)
	case "attach":
		if err := checkPeerVersion(m.SoftwareVersion, "client"); err != nil {
			return writeMessage(c, message{Type: "fatal", SoftwareVersion: version, Error: err.Error()})
		}
		return s.attach(c, m)
	case "shell_owner":
		return s.serveOwner(c, m)
	case "detach":
		if err := checkPeerVersion(m.SoftwareVersion, "client"); err != nil {
			return writeMessage(c, message{Type: "error", Error: err.Error()})
		}
		active, until, err := s.session.RequestDetach(time.Duration(m.TTLNanos))
		reply = message{Type: "pinned", PinUntil: until}
		if err == nil {
			err = active.ControlMessage(message{Type: "detach_requested"})
		}
		if err != nil {
			reply = message{Type: "error", Error: err.Error()}
		}
	case "shell_route_request":
		return s.requestShellRoute(c, m)
	case "shell_route_confirm":
		s.confirmShellRoute(c, m)
		return nil
	default:
		if s.hosted {
			return s.serveHostedTask(c, m)
		}
		return fmt.Errorf("unexpected local request")
	}
	return writeMessage(c, reply)
}

func (s *shellTask) reportTerminalExit(active *tmux.Attachment, exit tmux.Exit) {
	reason := exit.Reason
	if reason == "" {
		reason = "shell exited"
		if s.hosted {
			reason = fmt.Sprintf("shell exited (code %d)", exit.Code)
			if e, ok := errors.AsType[*exec.ExitError](exit.Err); ok {
				if status, ok := e.Sys().(syscall.WaitStatus); ok && status.Signaled() {
					reason = "shell terminated by " + status.Signal().String()
				}
			}
		} else if exit.Err != nil {
			reason = exit.Err.Error()
		}
	}
	logutil.WithID(s.registry.log, s.id().String()).Info(fmt.Sprintf("Shell exited (code %d): %s", exit.Code, cleanText(reason)))
	if active != nil {
		active.FinishExit(message{
			Type: "exit", Code: exit.Code, Reason: reason,
			DaemonShutdown: s.registry.isShuttingDown(),
			RetainedShells: s.retainedChildren(),
		})
	}
}

func validateShellAttach(m message) error {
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

func shellAttachOptions(m message) tmux.AttachOptions {
	return tmux.AttachOptions{
		TreeKey: m.TreeKey, Size: shellSize(m), Term: m.Term,
		Pin: m.Pinned, Existing: m.Action == "existing", Heartbeat: m.Heartbeat,
		Startup: tmux.Startup{Argv: m.Argv, NoLogin: m.NoLogin, NoProfile: m.NoProfile},
	}
}

func shellSize(m message) pty.Size {
	return pty.Size{Cols: max(m.Cols, 1), Rows: max(m.Rows, 1)}
}

func (s *shellTask) attach(c net.Conn, m message) (result error) {
	// The initial request deadline must not expire an attached shell.
	_ = c.SetReadDeadline(time.Time{})
	terminal, err := s.session.ClaimTerminal(m.Token)
	if err != nil {
		p := tmux.NewAttachment(nil)
		p.SetControlStream(c)
		return s.attachRejected(p, err)
	}
	defer terminal.Close()
	p := tmux.NewAttachment(terminal)
	p.SetControlStream(c)
	if m.Instance != 0 && m.Instance != s.id() {
		return s.attachRejected(p, tmux.ErrUnavailable)
	}
	p.CanApprove = s.hosted && m.CanApprove
	machine, _ := localMachineIdentity()
	if validMachineID(m.MachineID) && machine != m.MachineID && len(m.SourceHost) <= 256 {
		p.SourceHost = cleanText(m.SourceHost)
	}
	defer func() {
		s.mu.Lock()
		if grant := s.resourceApproval; grant != nil && grant.source == p && grant.treeKey == "" {
			s.finishApprovalLocked(false)
		}
		s.mu.Unlock()
	}()
	if err := validateShellAttach(m); err != nil {
		return s.attachRejected(p, err)
	}
	opts := shellAttachOptions(m)
	opts.Heartbeat = s.hosted && opts.Heartbeat
	if err := s.session.Attach(p, opts, func(key string, state tmux.Snapshot) error {
		return p.ControlMessage(message{Type: "ready", SoftwareVersion: version, Owner: s.registry.taskIDForSessionKey(state.OwnerKey),
			TreeKey: key, MachineID: machine, Pinned: state.Pinned, PinUntil: state.PinUntil, Instance: s.id(),
			PID: state.PID, Name: state.Name, Shell: state.Process.Shell, Program: state.Process.ProgramLine != ""})
	}); err != nil {
		return s.attachRejected(p, err)
	}
	s.resumeApproval(p, m)
	defer func() {
		detached, err := p.Disconnect()
		if err != nil || result != nil && detached.Released {
			s.reportAttachmentLoss(result, err)
		}
	}()
	return s.serveAttachment(p)
}

func (s *shellTask) attachRejected(p *tmux.Attachment, err error) error {
	if errors.Is(err, tmux.ErrTerminalEndpoint) {
		return p.ControlMessage(message{Type: "fatal", SoftwareVersion: version, Error: err.Error()})
	}
	if errors.Is(err, tmux.ErrUnavailable) {
		err = fmt.Errorf("shell changed or is unavailable; refresh with ssho pslist")
	}
	fatal := message{Type: "fatal"}
	if s.hosted {
		fatal.SoftwareVersion = version
		switch {
		case errors.Is(err, tmux.ErrEnded):
			err = fmt.Errorf("shell is exiting; use ssho shell HOST to create a new one")
		case errors.Is(err, tmux.ErrAttached):
			fatal.Reason = "already_attached"
			err = errShellAlreadyAttached
		case errors.Is(err, tmux.ErrParentRequired):
			fatal.Reason = "parent_required"
		}
	} else if errors.Is(err, tmux.ErrEnded) || errors.Is(err, tmux.ErrAttached) {
		err = fmt.Errorf("local shell unavailable or already attached")
	}
	fatal.Error = err.Error()
	_ = p.ControlMessage(fatal)
	if s.hosted {
		_ = p.SetControlReadDeadline(time.Now().Add(2 * time.Second))
		_, _ = p.ControlRead()
	}
	return err
}

func (s *shellTask) reportAttachmentLoss(cause, err error) {
	if cause != nil {
		logutil.WithID(s.registry.log, s.id().String()).Error(fmt.Sprintf("Shell attachment disconnected: %s", cleanText(cause.Error())))
	}
	if err != nil {
		logutil.WithID(s.registry.log, s.id().String()).Error(fmt.Sprintf("Could not release shell input: %s", cleanText(err.Error())))
	}
}

func (s *shellTask) detachAttachment(p *tmux.Attachment, request message) (bool, error) {
	var retention *time.Duration
	if request.Action != "switch" {
		duration := time.Duration(request.TTLNanos)
		retention = &duration
	}
	detached, err := s.session.Detach(p, retention)
	if _, failed := errors.AsType[tmux.PinFailure](err); failed {
		return false, p.ControlMessage(message{Type: "pin_failed", Error: err.Error()})
	}
	if err != nil {
		s.reportAttachmentLoss(nil, err)
	} else if detached.Released {
		logutil.WithID(s.registry.log, s.id().String()).Info("shell detached")
		err = p.FinishDetach(message{Type: "detached", Name: s.session.Name(), Pinned: detached.Pinned, PinUntil: detached.PinUntil})
	}
	return true, err
}

// The control loop translates messages while tmux runs the terminal byte stream.
func (s *shellTask) serveAttachment(p *tmux.Attachment) error {
	return s.session.ServeAttachment(p,
		func(request message) (bool, error) {
			return s.detachAttachment(p, request)
		}, func(request message) error {
			return s.attachmentControl(p, request)
		})
}

func (s *shellTask) attachmentControl(p *tmux.Attachment, request message) error {
	switch request.Type {
	case "approval_rejected":
		s.mu.Lock()
		if grant := s.resourceApproval; grant != nil && grant.source == p && grant.id == request.ApprovalID {
			s.finishApprovalLocked(false)
		}
		s.mu.Unlock()
		return nil
	case "session_targets":
		return p.ControlMessage(s.sessionTargets(request))
	case "console_inventory":
		return p.ControlMessage(consoleInventory(request, s.id()))
	case "resize":
		if err := s.session.ResizeAttached(p, shellSize(request)); err != nil {
			return fmt.Errorf("resize terminal: %w", err)
		}
		if s.hosted {
			return p.ControlMessage(message{Type: "resized", TerminalDisplay: terminalDisplay{Cols: request.Cols, Rows: request.Rows}})
		}
		return nil
	case "sh_child":
		req := shellSwitchRequest{Command: "sh", Pin: request.Pinned, Directory: s.session.WorkingDirectory(), Environment: s.environment}
		go func() { p.ChildResult(s.localShellRoute(nil, p, req)) }()
		return nil
	default:
		return fmt.Errorf("unexpected control message: %s", request.Type)
	}
}

func (s *shellTask) holdTree(conn net.Conn, m message) error {
	if checkPeerVersion(m.SoftwareVersion, "client") != nil {
		return writeMessage(conn, message{Type: "error", Error: "current shell attachment changed"})
	}
	release, ok := s.session.Hold(m.TreeKey)
	if !ok {
		return writeMessage(conn, message{Type: "error", Error: "current shell attachment changed"})
	}
	defer release()
	var grant *resourceApproval
	if m.ApprovalID != "" {
		var err error
		grant, err = s.reserveApproval(m.ApprovalID, m.TreeKey)
		if err != nil {
			return writeMessage(conn, message{Type: "error", Error: err.Error()})
		}
		defer s.withdrawApproval(grant)
	}
	if err := writeMessage(conn, message{Type: "tree_held"}); err != nil {
		return err
	}
	if grant != nil {
		// Revoking a review wakes its local UI. The tree remains reserved until
		// that client returns to the shell or its connection actually closes.
		stop := context.AfterFunc(grant.scope, func() {
			_ = streamMessage(conn, message{Type: "approval_ended"})
		})
		defer stop()
	}
	// EOF releases this reservation, including on client or SSH loss.
	var b [1]byte
	_, _ = conn.Read(b[:])
	return nil
}

func (s *shellTask) processConfig(directory string) tmux.ProcessConfig {
	home, err := sshoHomePath()
	if err != nil {
		return tmux.ProcessConfig{
			Directory: directory, TaskCgroup: s.registry.cgroup, SetupError: err,
			ReportDirectory: runtime.GOOS == "windows" && !s.hosted,
		}
	}
	var executable, sudoDir string
	setupErr := s.registry.cgroupErr
	if s.hosted {
		executable, _ = os.Executable()
		if setupErr == nil && executable != "" {
			sudoDir, err = prepareHostedSudo(executable)
			if err != nil {
				setupErr = fmt.Errorf("prepare sudo for managed shell: %w", err)
			}
		}
	}
	environment := s.environment
	if !s.hosted {
		environment = s.registry.withImportsLocked(environment)
	}
	return tmux.NewProcessConfig(tmux.ProcessOptions{
		ID: s.id().String(), Directory: directory, Environment: environment,
		Home: home, TaskCgroup: s.registry.cgroup,
		Executable: executable, SudoDir: sudoDir, SetupError: setupErr,
		Hosted: s.hosted,
	})
}

// Called while daemonTasks.mu is held by newShell.
func (s *daemonTasks) withImportsLocked(source []string) []string {
	var additions []string
	var names []string
	for _, registered := range s.entries {
		task, ok := registered.(*daemonResourceTask)
		if !ok {
			continue
		}
		task.mu.Lock()
		record := task.record
		task.mu.Unlock()
		if record.Host == "" {
			continue
		}
		name := strings.ToUpper(record.Host)
		name = strings.Map(func(r rune) rune {
			if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
				return r
			}
			return '_'
		}, name)
		if name == "" {
			continue
		}
		if name[0] >= '0' && name[0] <= '9' {
			name = "_" + name
		}
		if record.Kind == "network" && record.HostIP != "" {
			key := name + "_IP"
			names = append(names, key)
			additions = append(additions, key+"="+record.HostIP)
			continue
		}
		if !record.ImportHome || record.Mountpoint == "" {
			continue
		}
		for _, suffix := range []string{"", "_HOME"} {
			key := name + suffix
			names = append(names, key)
			additions = append(additions, key+"="+record.Mountpoint)
		}
	}
	if len(names) == 0 {
		return source
	}
	env := make([]string, 0, len(source)+len(additions))
	for _, item := range source {
		key, _, _ := strings.Cut(item, "=")
		remove := false
		for _, name := range names {
			if strings.EqualFold(key, name) {
				remove = true
				break
			}
		}
		if !remove {
			env = append(env, item)
		}
	}
	return append(env, additions...)
}

// Sudo can replace PATH before resolving its command. Only the local
// listener query needs the deployment path passed directly to system sudo.
func prepareHostedSudo(executable string) (string, error) {
	root := deployedStateRoot()
	if runtime.GOOS != "linux" || root == "" {
		return "", nil
	}
	const sudo = "/usr/bin/sudo"
	if _, err := os.Stat(sudo); err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	dir, err := prepareStateDir(root, "shell-bin")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "sudo")
	script := `#!/bin/sh
if [ "${1-}" = ssho ] && [ "${2-}" = lsof ]; then
    case $#:${3-} in
        2:|3::udp)
            shift
            exec ` + sudo + ` -- ` + shell.QuotePOSIX(executable) + ` "$@"
            ;;
    esac
fi
exec ` + sudo + ` "$@"
`
	staged, err := sys.StageSiblingFile(path, ".sudo-*", func(f *os.File) error {
		if _, err := f.WriteString(script); err != nil {
			return err
		}
		return f.Chmod(0700)
	})
	if err != nil {
		return "", err
	}
	defer os.Remove(staged)
	return dir, os.Rename(staged, path)
}

func requestShellRetention(c io.ReadWriter, request message) error {
	request.SoftwareVersion = version
	if err := writeMessage(c, request); err != nil {
		return err
	}
	reply, err := readMessage(c)
	if err != nil {
		return err
	}
	if reply.Type != "pinned" {
		return fmt.Errorf("%s: %s", request.Type, reply.Error)
	}
	return nil
}

// A root lease belongs to the frontend. A child on another daemon gets its
// parent identity and private entry token from this lease.
func (s *shellTask) serveOwner(c net.Conn, m message) (result error) {
	if m.Instance != s.id() || m.SoftwareVersion != version ||
		m.Owner != 0 || m.Token != "" ||
		!s.session.ClaimOwner() {
		return writeMessage(c, message{Type: "error", Error: "shell owner unavailable"})
	}
	defer func() { s.ownerConnectionEnded(result) }()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-s.session.Done():
			c.Close()
		case <-done:
		}
	}()
	if activity := accountActivity.Load(); activity != nil {
		return activity.serve(c, leaseRequest{Kind: "heartbeat"}, s.hosted)
	}
	return fmt.Errorf("account daemon unavailable")
}

func (s *shellTask) ownerConnectionEnded(cause error) {
	live, stopping := s.session.OwnerEnded()
	if !live {
		return
	}
	reason := "Shell owner released its lease"
	level := slog.LevelInfo
	if cause == io.EOF {
		reason = "Shell owner connection closed"
	} else if cause != nil {
		level = slog.LevelError
		reason = "Shell owner connection ended: " + cleanText(cause.Error())
	}
	s.reportScopeEnd(level, reason, stopping)
}

func (s *shellTask) reportScopeEnd(level slog.Level, reason string, stopping bool) {
	outcome := "Keeping pinned shell."
	if stopping {
		outcome = "Stopping unpinned shell."
	}
	logutil.WithID(s.registry.log, s.id().String()).Log(context.Background(), level, fmt.Sprintf("%s. %s", reason, outcome))
}

func (s *shellTask) retainedChildren() []retainedShell {
	var retained []retainedShell
	for _, child := range s.session.RetainedChildren() {
		retained = append(retained, retainedShell{Instance: s.registry.taskIDForSessionKey(child.Key), Name: child.Name, PinUntil: child.PinUntil})
	}

	slices.SortFunc(retained, func(a, b retainedShell) int {
		return cmp.Or(cmp.Compare(a.Host, b.Host), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Instance, b.Instance))
	})
	return retained[:min(len(retained), 64)]
}
