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
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	"github.com/jay-waves/sshore/internal/pty"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/tmux"
)

// shellTask is the daemon endpoint for a terminal session.
type shellTask struct {
	shellRoutes map[string]*shellRoute
	mu          sync.Mutex // Protect daemon routes and attachment metadata.
	session     *tmux.Session
	attachment  *tmux.Attachment
	sourceHost  string

	registry    *daemonTasks
	hosted      bool
	environment []string
}

func (s *shellTask) id() TaskID { return s.session.ID() }

func (s *shellTask) target() sessionTarget {
	return sessionTarget{Instance: s.id(), Hosted: s.hosted}
}

func (s *shellTask) snapshot() shellView {
	state := s.session.Snapshot()
	view := shellView{Owner: state.OwnerID, Pinned: state.Pinned, PinUntil: state.PinUntil,
		Instance: s.id(), Hosted: s.hosted, PID: state.PID, Shell: state.Process.Shell,
		ProgramLine: state.Process.ProgramLine, State: state.State,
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
		if err := checkPeerProtocol(m.ProtocolVersion, "terminal client"); err != nil {
			return err
		}
		return s.session.OfferTerminal(c, m.Compression, func(token string) error {
			return writeMessage(c, message{Type: "terminal_ready", ProtocolVersion: protocolVersion, Token: token, Compression: m.Compression})
		})
	case "attach":
		if err := checkPeerProtocol(m.ProtocolVersion, "client"); err != nil {
			return writeMessage(c, message{Type: "fatal", ProtocolVersion: protocolVersion, Error: err.Error()})
		}
		return s.attach(c, m)
	case "shell_owner":
		return s.serveOwner(c, m)
	case "detach", "persist":
		if err := checkPeerProtocol(m.ProtocolVersion, "client"); err != nil {
			return writeMessage(c, message{Type: "error", Error: err.Error()})
		}
		active, until, err := s.session.PinActive(nil, time.Duration(m.TTLNanos))
		reply = message{Type: "pinned", PinUntil: until}
		if err == nil {
			notification := "detach_requested"
			if m.Type == "persist" {
				notification = "persisted"
			}
			err = writeAttachmentMessage(active, message{Type: notification})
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
		if exit.Err != nil {
			reason = exit.Err.Error()
		} else if exit.Code != 0 || s.hosted {
			reason = fmt.Sprintf("shell exited (code %d)", exit.Code)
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
	return pty.Size{Cols: max(int(m.Cols), 1), Rows: max(int(m.Rows), 1)}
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
	sourceHost := ""
	machine, _ := localMachineIdentity()
	if validMachineID(m.MachineID) && machine != m.MachineID && len(m.SourceHost) <= 256 {
		sourceHost = cleanText(m.SourceHost)
	}
	if err := validateShellAttach(m); err != nil {
		return s.attachRejected(p, err)
	}
	opts := shellAttachOptions(m)
	heartbeat := false
	if err := s.session.Attach(p, opts, func(key string, state tmux.Snapshot) error {
		s.mu.Lock()
		s.attachment, s.sourceHost = p, sourceHost
		s.mu.Unlock()
		heartbeat = s.hosted && m.Heartbeat && state.Pinned
		return writeAttachmentMessage(p, message{Type: "ready", ProtocolVersion: protocolVersion, Owner: state.OwnerID,
			TreeKey: key, MachineID: machine, Pinned: state.Pinned, PinUntil: state.PinUntil, Instance: s.id(),
			PID: state.PID, Shell: state.Process.Shell, Program: state.Process.ProgramLine != ""})
	}); err != nil {
		s.clearAttachment(p)
		return s.attachRejected(p, err)
	}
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
		s.attachment, s.sourceHost = nil, ""
	}
	s.mu.Unlock()
}

func (s *shellTask) attachRejected(p *tmux.Attachment, err error) error {
	if errors.Is(err, tmux.ErrTerminalEndpoint) {
		return writeAttachmentMessage(p, message{Type: "fatal", ProtocolVersion: protocolVersion, Error: err.Error()})
	}
	if errors.Is(err, tmux.ErrUnavailable) {
		err = fmt.Errorf("shell changed or is unavailable; refresh with ssho pslist")
	}
	fatal := message{Type: "fatal"}
	if s.hosted {
		fatal.ProtocolVersion = protocolVersion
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
		err = s.finishDetach(p, message{Type: "detached", Pinned: detached.Pinned, PinUntil: detached.PinUntil})
	}
	return true, err
}

// The control loop translates messages while tmux runs the terminal byte stream.
func (s *shellTask) serveAttachment(p *tmux.Attachment, heartbeat bool) error {
	for {
		if heartbeat {
			_ = setAttachmentReadDeadline(p, time.Now().Add(heartbeatTimeout))
		}
		request, err := readMessage(p.Control())
		if err != nil {
			return err
		}
		if s.hosted && request.Type == "pulse" {
			heartbeat = true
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
		case "persist":
			reply := message{Type: "persisted"}
			if _, _, err := s.session.PinActive(p, 0); err != nil {
				reply = message{Type: "pin_failed", Error: err.Error()}
			}
			if err := writeAttachmentMessage(p, reply); err != nil {
				return err
			}
			continue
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
	if checkPeerProtocol(m.ProtocolVersion, "client") != nil {
		return writeMessage(conn, message{Type: "error", Error: "current shell attachment changed"})
	}
	release, ok := s.session.Hold(m.TreeKey)
	if !ok {
		return writeMessage(conn, message{Type: "error", Error: "current shell attachment changed"})
	}
	defer release()
	if err := writeMessage(conn, message{Type: "tree_held"}); err != nil {
		return err
	}
	// EOF releases this reservation, including on client or SSH loss.
	var b [1]byte
	_, _ = conn.Read(b[:])
	return nil
}

func (s *shellTask) processConfig(directory string) tmux.ProcessConfig {
	l := pty.Launch{Directory: directory, Environment: s.environment, Args: []string{"--shell"}}
	var err error
	l.Worker, err = nativeWorkerPath("ssho-pty")
	if err == nil {
		l.Home, err = sshoHomePath()
	}
	if s.hosted {
		if err == nil {
			l.HostedExecutable, err = os.Executable()
		}
	} else {
		l.Environment = s.registry.withImportsLocked(l.Environment)
	}
	if err == nil {
		var dir string
		dir, err = s.registry.workerKeysLocked()
		if err == nil {
			if l.Environment == nil {
				l.Environment = os.Environ()
			}
			l.Environment = append(slices.Clip(l.Environment), "SSHO_WORKER_KEYS="+dir)
		}
	}
	return tmux.ProcessConfig{Launch: l, SetupError: err}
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
		if record.Kind == "tunnel" && record.HostIP != "" {
			if record.Direction == "->" {
				continue
			}
			if record.Remote != "" && record.Remote != "127.0.0.1" {
				name += "_" + strings.ReplaceAll(record.Remote, ".", "_")
			}
			key := name + "_IP"
			if slices.Contains(names, key) {
				continue
			}
			names = append(names, key)
			additions = append(additions, key+"="+record.HostIP)
			continue
		}
		if !record.ExposeMountPaths || record.Mountpoint == "" {
			continue
		}
		names = append(names, name, name+"_HOME")
		additions = append(additions, name+"="+record.Mountpoint)
		if strings.HasPrefix(record.RemoteHome, "/") && mountRootContains(record.Remote, record.RemoteHome, record.WindowsPaths) {
			root := strings.TrimSuffix(path.Clean(record.Remote), "/")
			relative := path.Clean(record.RemoteHome)[len(root):]
			relative = mountMirrorPath(relative, record.WindowsPaths && root == "")
			home := filepath.Join(record.Mountpoint, filepath.FromSlash(strings.TrimPrefix(relative, "/")))
			additions = append(additions, name+"_HOME="+home)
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

func requestShellRetention(c io.ReadWriter, request message) error {
	request.ProtocolVersion = protocolVersion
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
	if err := checkPeerProtocol(m.ProtocolVersion, "shell owner"); err != nil {
		return writeMessage(c, message{Type: "error", ProtocolVersion: protocolVersion, Error: err.Error()})
	}
	if !s.session.ClaimOwner() {
		return writeMessage(c, message{Type: "error", ProtocolVersion: protocolVersion, Error: "shell owner unavailable"})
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
		return activity.serve(c, leaseRequest{}, s.hosted)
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
		retained = append(retained, retainedShell{Instance: child.ID, PinUntil: child.PinUntil})
	}

	slices.SortFunc(retained, func(a, b retainedShell) int {
		return cmp.Or(cmp.Compare(a.Host, b.Host), cmp.Compare(a.Instance, b.Instance))
	})
	return retained[:min(len(retained), 64)]
}

// The daemon owns both ends of the local transport. Never reuse a user's SSH
// identity or accept a key directory from a shell creation request.
func (s *daemonTasks) workerKeysLocked() (string, error) {
	if s.workerKeys != "" {
		return s.workerKeys, nil
	}
	root, err := daemonDirectory()
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(root, "pty-")
	if err != nil {
		return "", err
	}
	defer func() {
		if s.workerKeys == "" {
			_ = os.RemoveAll(dir)
		}
	}()
	if err := sys.EnsurePrivateStatePath(dir, true); err != nil {
		return "", err
	}
	for _, name := range []string{"ssho_client", "ssho_host"} {
		if _, err := createKeyPair(filepath.Join(dir, name), nil); err != nil {
			return "", err
		}
	}
	s.workerKeys = dir
	return dir, nil
}

func (s *daemonTasks) removeWorkerKeys() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.workerKeys != "" {
		if err := os.RemoveAll(s.workerKeys); err != nil {
			s.log.Warn("remove PTY keys", "error", err)
		}
	}
}
