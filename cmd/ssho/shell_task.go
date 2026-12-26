package main

import (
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
)

// shellTask is the daemon endpoint for a terminal session.
type shellTask struct {
	shellRoutes map[string]*shellRoute
	mu          sync.Mutex // Protect daemon routes.
	session     *terminalSession
	registry    *daemonTasks
	hosted      bool
	environment []string
}

func (s *shellTask) id() TaskID { return s.session.id }

func (s *shellTask) stopTask() error {
	return s.session.Stop("killed by ssho kill")
}

func handleTask[Request any](c net.Conn, h Header, handler func(net.Conn, Request) error) error {
	var req Request
	if err := h.decode(&req); err != nil {
		return err
	}
	return handler(c, req)
}

func (s *shellTask) serveTask(c net.Conn, h Header) error {
	if err := checkPeerProtocol(h.ProtocolVersion, "client"); err != nil {
		return writeControlJSON(c, Header{Type: "fatal", ProtocolVersion: protocolVersion, Error: err.Error()})
	}
	switch h.Type {
	case "tree_hold":
		return handleTask(c, h, s.holdTree)
	case "terminal_open":
		var req terminalOffer
		if err := h.decode(&req); err != nil {
			return err
		}
		return s.session.OfferTerminal(c, req.Compression, func(token string) error {
			return writeControlJSON(c, terminalOffer{requestHeader("terminal_ready"), req.Compression, token})
		})
	case "attach":
		return handleTask(c, h, s.attach)
	case "shell_owner":
		return handleTask(c, h, s.serveOwner)
	case "shell_route_request":
		return handleTask(c, h, s.requestShellRoute)

	default:
		return writeControlJSON(c, Header{Type: "fatal", Error: "unknown shell operation"})
	}
}

func (s *shellTask) reportTerminalExit(active *sessionAttachment, exit sessionExit) {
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
		s.finishExit(active, shellExit{Header: Header{Type: "exit", Reason: reason}, Code: exit.Code,
			DaemonShutdown: s.registry.isShuttingDown(),
			Children:       s.session.RetainedChildren(),
		})
	}
}

func (s *shellTask) finishExit(active *sessionAttachment, m shellExit) {
	m.TerminalOffset, m.OutputIncomplete = active.OutputStatus()
	_ = writeAttachmentMessage(active, m)
	select {
	case <-active.Done():
	case <-time.After(2 * time.Second):
		active.Close()
	}
}

func (s *shellTask) finishDetach(p *sessionAttachment, m detachNoticeFrame) error {
	if err := writeAttachmentMessage(p, m); err != nil {
		return err
	}
	_ = setAttachmentReadDeadline(p, time.Now().Add(2*time.Second))
	ack, err := readMessage(p.control)
	if err != nil {
		return err
	}
	if ack.Type != "bye" {
		return fmt.Errorf("expected bye in detach handshake, received %s", ack.Type)
	}
	return nil
}

func setAttachmentReadDeadline(p *sessionAttachment, deadline time.Time) error {
	control, ok := p.control.(interface{ SetReadDeadline(time.Time) error })
	if !ok {
		return nil
	}
	return control.SetReadDeadline(deadline)
}

func validateShellAttach(m attachOptions) error {
	if m.Existing && m.hasStartup() {
		return fmt.Errorf("startup options require a new shell")
	}
	if m.Term == "" || len(m.Term) > 128 || strings.ContainsAny(m.Term, "\x00\r\n\x1b") {
		return fmt.Errorf("invalid TERM")
	}
	if !m.Size.valid() {
		return fmt.Errorf("invalid terminal size")
	}
	return nil
}

func (size ptySize) valid() bool {
	return size.Cols > 0 && size.Cols <= 65535 && size.Rows > 0 && size.Rows <= 65535
}

func (s *shellTask) attach(c net.Conn, m attachRequest) (result error) {
	// The initial request deadline must not expire an attached shell.
	_ = c.SetReadDeadline(time.Time{})
	terminal, err := s.session.ClaimTerminal(m.Token)
	if err != nil {
		p := newAttachment(nil)
		p.control = c
		return s.attachRejected(p, err)
	}
	defer terminal.Close()
	p := newAttachment(terminal)
	p.control = c
	if m.Instance != 0 && m.Instance != s.id() {
		return s.attachRejected(p, errSessionUnavailable)
	}

	machine, _ := localMachineIdentity()
	if validMachineID(m.MachineID) && machine != m.MachineID && len(m.SourceHost) <= 256 {
		p.sourceHost = cleanText(m.SourceHost)
	}
	if err := validateShellAttach(m.Options); err != nil {
		return s.attachRejected(p, err)
	}
	opts := m.Options
	heartbeat := false
	if err := s.session.Attach(p, opts, func(key string, state Shell) error {
		heartbeat = s.hosted && m.Heartbeat && state.Pinned
		program := state.ProgramLine != ""
		state.ProgramLine, state.Directory = "", ""
		return writeAttachmentMessage(p, shellReady{Header: requestHeader("ready"), Session: state, TreeKey: key, MachineID: machine, Program: program})
	}); err != nil {

		return s.attachRejected(p, err)
	}
	defer func() {

		detached, err := p.Disconnect()
		if err != nil || result != nil && detached.Released {
			s.reportAttachmentLoss(result, err)
		}
	}()
	return s.serveAttachment(p, heartbeat)
}

func (s *shellTask) attachRejected(p *sessionAttachment, err error) error {
	if errors.Is(err, errSessionTerminalEndpoint) {
		return writeAttachmentMessage(p, Header{Type: "fatal", ProtocolVersion: protocolVersion, Error: err.Error()})
	}
	if errors.Is(err, errSessionUnavailable) {
		err = fmt.Errorf("shell changed or is unavailable; refresh with ssho pslist")
	}
	fatal := Header{Type: "fatal"}
	if s.hosted {
		fatal.ProtocolVersion = protocolVersion
		switch {
		case errors.Is(err, errSessionEnded):
			err = fmt.Errorf("shell is exiting; use ssho shell HOST to create a new one")
		case errors.Is(err, errSessionAttached):
			fatal.Reason = "already_attached"
			err = errShellAlreadyAttached
		case errors.Is(err, errSessionParentRequired):
			fatal.Reason = "parent_required"
		}
	} else if errors.Is(err, errSessionEnded) || errors.Is(err, errSessionAttached) {
		err = fmt.Errorf("local shell unavailable or already attached")
	}
	fatal.Error = err.Error()
	_ = writeAttachmentMessage(p, fatal)
	if s.hosted {
		_ = setAttachmentReadDeadline(p, time.Now().Add(2*time.Second))
		_, _ = readMessage(p.control)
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

func (s *shellTask) detachAttachment(p *sessionAttachment, request detachRequest) (bool, error) {
	var retention *time.Duration
	if !request.Switch {
		duration := time.Duration(request.TTLNanos)
		retention = &duration
	}
	detached, err := s.session.Detach(p, retention)
	if _, failed := errors.AsType[pinFailure](err); failed {
		return false, writeAttachmentMessage(p, Header{Type: "pin_failed", Error: err.Error()})
	}
	if err != nil {
		s.reportAttachmentLoss(nil, err)
	} else if detached.Released {
		notice := "Shell suspended for session switch"
		if detached.Pinned {
			notice = "Shell detached (" + retentionDetail(detached.Screen, detached.PinUntil) + ")"
		}
		logutil.WithID(s.registry.log, s.id().String()).Info(notice)
		err = s.finishDetach(p, detachNoticeFrame{Header{Type: "detached"}, detached.PinUntil})
	}
	return true, err
}

// The control loop translates messages while the session handles the terminal byte stream.
func (s *shellTask) serveAttachment(p *sessionAttachment, heartbeat bool) error {
	for {
		if heartbeat {
			_ = setAttachmentReadDeadline(p, time.Now().Add(heartbeatTimeout))
		}
		request, err := readMessage(p.control)
		if err != nil {
			return err
		}
		switch request.Type {
		case "pulse":
			if !s.hosted {
				return fmt.Errorf("unexpected heartbeat")
			}
			heartbeat = true
			if err := writeAttachmentMessage(p, Header{Type: "alive"}); err != nil {
				return err
			}
		case "detach":
			var req detachRequest
			if err := request.decode(&req); err != nil {
				return err
			}
			finished, err := s.detachAttachment(p, req)
			if finished || err != nil {
				return err
			}
		case "input_barrier":
			var barrier inputBarrier
			if err := request.decode(&barrier); err != nil {
				return err
			}
			ready, err := p.DrainInput(barrier.TerminalOffset)
			if err != nil {
				return err
			}
			if ready {
				if err := writeAttachmentMessage(p, Header{Type: "input_drained"}); err != nil {
					return err
				}
			}
		case "redraw":
			s.session.Redraw(p)
		case "resize":
			var req resizeTerminal
			if err := request.decode(&req); err != nil {
				return err
			}
			if !req.Size.valid() {
				return fmt.Errorf("invalid terminal size")
			}
			if err := s.session.ResizeAttached(p, req.Size); err != nil {
				return fmt.Errorf("resize terminal: %w", err)
			}
		case "sh_child":
			var req startChild
			if err := request.decode(&req); err != nil {
				return err
			}
			child := ShellSwitchRequest{Command: "sh", Pin: req.Pin, Directory: s.session.WorkingDirectory(), Environment: s.environment}
			go func() {
				if err := s.localShellRoute(nil, p, child); err != nil {
					_ = writeAttachmentMessage(p, Header{Type: "sh_child_error", Error: err.Error()})
				}
			}()
		default:
			return fmt.Errorf("unexpected control message: %s", request.Type)
		}
	}
}

func (s *shellTask) holdTree(conn net.Conn, m treeHold) error {
	release, ok := s.session.Hold(m.TreeKey)
	if !ok {
		return writeControlJSON(conn, Header{Type: "error", Error: "current shell attachment changed"})
	}
	defer release()
	if err := writeControlJSON(conn, Header{Type: "tree_held"}); err != nil {
		return err
	}
	// EOF releases this reservation, including on client or SSH loss.
	var b [1]byte
	_, _ = conn.Read(b[:])
	return nil
}

func (s *shellTask) processConfig(directory string) ptyLaunch {
	l := ptyLaunch{Directory: directory, Environment: s.environment}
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

	l.SetupError = err
	return l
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

// A root lease belongs to the frontend. A child on another daemon gets its
// parent identity and private entry token from this lease.
func (s *shellTask) serveOwner(c net.Conn, m shellOwner) (result error) {
	if m.Instance != s.id() {
		return writeControlJSON(c, Header{Type: "error", Error: "shell owner unavailable"})
	}
	if !s.session.ClaimOwner() {
		return writeControlJSON(c, Header{Type: "error", ProtocolVersion: protocolVersion, Error: "shell owner unavailable"})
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
	outcome := "Stopping shell after disconnect."
	if !stopping {
		state := s.session.Shell()
		outcome = "Shell remains active."
		if state.Pinned {
			outcome = "Shell remains available (" + retentionDetail(state.Screen, state.PinUntil) + ")."
		}
	}
	logutil.WithID(s.registry.log, s.id().String()).Log(context.Background(), level, fmt.Sprintf("%s. %s", reason, outcome))
}
