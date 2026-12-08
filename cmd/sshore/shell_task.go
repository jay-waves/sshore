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
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	"github.com/jay-waves/sshore/internal/mnt"
	"github.com/jay-waves/sshore/internal/pty"
	"github.com/jay-waves/sshore/internal/tmux"
)

// shellTask is the daemon endpoint for a terminal session.
type shellTask struct {
	shellRoutes      map[string]*shellRoute
	resourceApproval *resourceApproval
	mu               sync.Mutex // Protect daemon routes, attachment metadata and approvals.
	session          *tmux.Session
	attachment       *tmux.Attachment
	canApprove       bool
	sourceHost       string

	registry        *daemonTasks
	hosted          bool
	environment     []string
	wslDistribution string
}

func (s *shellTask) id() TaskID { return s.session.ID() }

func (s *shellTask) target() sessionTarget {
	return sessionTarget{Name: s.session.Name(), Instance: s.id(), Hosted: s.hosted}
}

func (s *shellTask) taskName() string { return s.session.Name() }

func (s *shellTask) snapshot() shellView {
	state := s.session.Snapshot()
	view := shellView{Owner: state.OwnerID, Pinned: state.Pinned, PinUntil: state.PinUntil,
		Instance: s.id(), Name: state.Name, Hosted: s.hosted, PID: state.PID, Shell: state.Process.Shell,
		Program: state.Process.ProgramLine != "", ProgramLine: state.Process.ProgramLine, State: state.State,
		DetachedAt: state.DetachedAt, Stopping: state.Stopping,
		Directory: state.Directory}
	if state.Active != nil {
		s.mu.Lock()
		if s.attachment == state.Active {
			view.SourceHost = s.sourceHost
		}
		s.mu.Unlock()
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
		return s.session.OfferTerminal(c, m.Compression, func(token string) error {
			return writeMessage(c, message{Type: "terminal_ready", SoftwareVersion: version, Token: token, Compression: m.Compression})
		})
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
			err = writeAttachmentMessage(active, message{Type: "detach_requested"})
		}
		if err != nil {
			reply = message{Type: "error", Error: err.Error()}
		}
	case "shell_route_request":
		return s.requestShellRoute(c, m)
	case "shell_route_confirm":
		s.confirmShellRoute(c, m)
		return nil
	case "route_resource":
		if !s.hosted {
			return fmt.Errorf("unexpected local request")
		}
		s.serveRoutedResource(c, m)
		return nil
	case "approval_request":
		if !s.hosted {
			return fmt.Errorf("unexpected local request")
		}
		if err := s.requestApproval(c, m); err != nil {
			return writeMessage(c, message{Type: "error", SoftwareVersion: version, Error: err.Error()})
		}
		return nil
	default:
		if s.hosted {
			return writeMessage(c, message{Type: "fatal", Error: "unsupported hosted shell operation"})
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
		s.finishExit(active, message{
			Type: "exit", Code: exit.Code, Reason: reason,
			DaemonShutdown: s.registry.isShuttingDown(),
			RetainedShells: s.retainedChildren(),
		})
	}
}

func (s *shellTask) finishExit(active *tmux.Attachment, m message) {
	m.TerminalOffset, m.OutputIncomplete = active.OutputStatus()
	_ = writeAttachmentMessage(active, m)
	select {
	case <-active.Done():
	case <-time.After(2 * time.Second):
		active.Close()
	}
}

func (s *shellTask) finishDetach(p *tmux.Attachment, m message) error {
	if err := writeAttachmentMessage(p, m); err != nil {
		return err
	}
	_ = setAttachmentReadDeadline(p, time.Now().Add(2*time.Second))
	ack, err := readMessage(p.Control())
	if err != nil {
		return err
	}
	if ack.Type != "bye" {
		return fmt.Errorf("expected bye in detach handshake, received %s", ack.Type)
	}
	return nil
}

func setAttachmentReadDeadline(p *tmux.Attachment, deadline time.Time) error {
	control, ok := p.Control().(interface{ SetReadDeadline(time.Time) error })
	if !ok {
		return nil
	}
	return control.SetReadDeadline(deadline)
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
		Pin: m.Pinned, Existing: m.Action == "existing",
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
		p.SetControl(c)
		return s.attachRejected(p, err)
	}
	defer terminal.Close()
	p := tmux.NewAttachment(terminal)
	p.SetControl(c)
	if m.Instance != 0 && m.Instance != s.id() {
		return s.attachRejected(p, tmux.ErrUnavailable)
	}
	canApprove := s.hosted && m.CanApprove
	sourceHost := ""
	machine, _ := localMachineIdentity()
	if validMachineID(m.MachineID) && machine != m.MachineID && len(m.SourceHost) <= 256 {
		sourceHost = cleanText(m.SourceHost)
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
	heartbeat := false
	if err := s.session.Attach(p, opts, func(key string, state tmux.Snapshot) error {
		s.mu.Lock()
		s.attachment, s.canApprove, s.sourceHost = p, canApprove, sourceHost
		s.mu.Unlock()
		heartbeat = s.hosted && m.Heartbeat && state.Pinned
		return writeAttachmentMessage(p, message{Type: "ready", SoftwareVersion: version, Owner: state.OwnerID,
			TreeKey: key, MachineID: machine, Pinned: state.Pinned, PinUntil: state.PinUntil, Instance: s.id(),
			PID: state.PID, Name: state.Name, Shell: state.Process.Shell, Program: state.Process.ProgramLine != ""})
	}); err != nil {
		s.clearAttachment(p)
		return s.attachRejected(p, err)
	}
	s.resumeApproval(p, m)
	defer func() {
		s.clearAttachment(p)
		detached, err := p.Disconnect()
		if err != nil || result != nil && detached.Released {
			s.reportAttachmentLoss(result, err)
		}
	}()
	return s.serveAttachment(p, heartbeat)
}

func (s *shellTask) clearAttachment(p *tmux.Attachment) {
	s.mu.Lock()
	if s.attachment == p {
		s.attachment, s.canApprove, s.sourceHost = nil, false, ""
	}
	s.mu.Unlock()
}

func (s *shellTask) attachRejected(p *tmux.Attachment, err error) error {
	if errors.Is(err, tmux.ErrTerminalEndpoint) {
		return writeAttachmentMessage(p, message{Type: "fatal", SoftwareVersion: version, Error: err.Error()})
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
	_ = writeAttachmentMessage(p, fatal)
	if s.hosted {
		_ = setAttachmentReadDeadline(p, time.Now().Add(2*time.Second))
		_, _ = readMessage(p.Control())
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
		return false, writeAttachmentMessage(p, message{Type: "pin_failed", Error: err.Error()})
	}
	if err != nil {
		s.reportAttachmentLoss(nil, err)
	} else if detached.Released {
		logutil.WithID(s.registry.log, s.id().String()).Info("shell detached")
		err = s.finishDetach(p, message{Type: "detached", Name: s.session.Name(), Pinned: detached.Pinned, PinUntil: detached.PinUntil})
	}
	return true, err
}

// The control loop translates messages while tmux runs the terminal byte stream.
func (s *shellTask) serveAttachment(p *tmux.Attachment, heartbeat bool) error {
	for {
		if heartbeat {
			_ = setAttachmentReadDeadline(p, time.Now().Add(HeartbeatTimeout))
		}
		request, err := readMessage(p.Control())
		if err != nil {
			return err
		}
		if heartbeat && request.Type == "pulse" {
			if err := writeAttachmentMessage(p, message{Type: "alive"}); err != nil {
				return err
			}
			continue
		}
		if request.Type == "detach" {
			finished, err := s.detachAttachment(p, request)
			if finished || err != nil {
				return err
			}
			continue
		}
		switch request.Type {
		case "input_barrier":
			ready, err := p.DrainInput(request.TerminalOffset)
			if err != nil {
				return err
			}
			if ready {
				if err := writeAttachmentMessage(p, message{Type: "input_drained"}); err != nil {
					return err
				}
			}
			continue
		case "redraw":
			s.session.Redraw(p)
			continue
		}
		if err := s.attachmentControl(p, request); err != nil {
			return err
		}
	}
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
		return writeAttachmentMessage(p, s.sessionTargets(request))
	case "console_inventory":
		return writeAttachmentMessage(p, consoleInventory(request, s.id()))
	case "resize":
		if err := s.session.ResizeAttached(p, shellSize(request)); err != nil {
			return fmt.Errorf("resize terminal: %w", err)
		}
		return nil
	case "sh_child":
		req := shellSwitchRequest{Command: "sh", Pin: request.Pinned, Directory: s.session.WorkingDirectory(), Environment: s.environment}
		go func() {
			if err := s.localShellRoute(nil, p, req); err != nil {
				_ = writeAttachmentMessage(p, message{Type: "sh_child_error", Error: err.Error()})
			}
		}()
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

func (s *shellTask) processConfig(directory string, id TaskID) tmux.ProcessConfig {
	home, err := sshoHomePath()
	if err != nil {
		return tmux.ProcessConfig{
			Directory: directory, TaskCgroup: s.registry.cgroup, SetupError: err,
			ReportDirectory: runtime.GOOS == "windows" && !s.hosted,
		}
	}
	var executable string
	setupErr := s.registry.cgroupErr
	if s.hosted {
		executable, _ = os.Executable()
	}
	environment := s.environment
	var wslVariables, wslPathVariables []string
	if !s.hosted {
		environment, wslVariables, wslPathVariables = s.registry.withImportsLocked(environment)
	}
	return tmux.NewProcessConfig(tmux.ProcessOptions{
		ID: id.String(), Directory: directory, Environment: environment,
		WSLVariables: wslVariables, WSLPathVariables: wslPathVariables,
		Home: home, TaskCgroup: s.registry.cgroup,
		Executable: executable, SetupError: setupErr,
		Hosted: s.hosted, WSLDistribution: s.wslDistribution,
	})
}

// Called while daemonTasks.mu is held by newShell.
func (s *daemonTasks) withImportsLocked(source []string) ([]string, []string, []string) {
	var additions []string
	var names []string
	var wslVariables, wslPathVariables []string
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
		if record.Kind == "tunnel" && record.HostIP != "" {
			key := name + "_IP"
			names = append(names, key)
			additions = append(additions, key+"="+record.HostIP)
			wslVariables = append(wslVariables, key)
			continue
		}
		if !record.ExposeMountPaths || record.Mountpoint == "" {
			continue
		}
		names = append(names, name, name+"_HOME")
		wslPathVariables = append(wslPathVariables, name, name+"_HOME")
		additions = append(additions, name+"="+record.Mountpoint)
		if strings.HasPrefix(record.RemoteHome, "/") && mnt.RootContains(record.Remote, record.RemoteHome, record.WindowsPaths) {
			root := strings.TrimSuffix(path.Clean(record.Remote), "/")
			relative := path.Clean(record.RemoteHome)[len(root):]
			relative = mnt.MirrorPath(relative, record.WindowsPaths && root == "")
			home := filepath.Join(record.Mountpoint, filepath.FromSlash(strings.TrimPrefix(relative, "/")))
			additions = append(additions, name+"_HOME="+home)
		}
	}
	if len(names) == 0 {
		return source, nil, nil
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
	return append(env, additions...), wslVariables, wslPathVariables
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
	if m.Instance != s.id() || m.Owner != 0 || m.Token != "" {
		return writeMessage(c, message{Type: "error", Error: "shell owner unavailable"})
	}
	if err := checkPeerVersion(m.SoftwareVersion, "shell owner"); err != nil {
		return writeMessage(c, message{Type: "error", SoftwareVersion: version, Error: err.Error()})
	}
	if !s.session.ClaimOwner() {
		return writeMessage(c, message{Type: "error", SoftwareVersion: version, Error: "shell owner unavailable"})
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
		return activity.serve(c, leaseRequest{})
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
		retained = append(retained, retainedShell{Instance: child.ID, Name: child.Name, PinUntil: child.PinUntil})
	}

	slices.SortFunc(retained, func(a, b retainedShell) int {
		return cmp.Or(cmp.Compare(a.Host, b.Host), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Instance, b.Instance))
	})
	return retained[:min(len(retained), 64)]
}
