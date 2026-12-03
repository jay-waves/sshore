package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/jay-waves/sshore/internal/shell"
	"github.com/jay-waves/sshore/internal/tmux"
	"golang.org/x/term"
)

// A parent grants access to a target until its route is retired.
type shellRoute struct {
	target       *shellTask
	drain        context.Context
	confirmation *shellRouteConfirmation // consumed once under the shell lock
}

type shellRouteConfirmation struct {
	token  string
	result chan error
}

type shellSwitchRequest struct {
	Directory                                 string
	Environment                               []string
	Command, Name, Instance, StartupDirectory string
	Argv                                      []string
	Pin, NoLogin, NoProfile, NoEscape         bool
}

func (s *shellTask) requestShellRoute(c net.Conn, request message) error {
	if err := checkPeerVersion(request.SoftwareVersion, "launcher"); err != nil {
		return writeMessage(c, message{Type: "fatal", Error: err.Error()})
	}
	parent := s.frontend(s.session.Snapshot().Active)
	if parent == nil || request.Switch == nil {
		return writeMessage(c, message{Type: "fatal", Error: "managed attachment and shell request required"})
	}
	if err := s.localShellRoute(c, parent, *request.Switch); err != nil {
		return writeMessage(c, message{Type: "fatal", Error: err.Error()})
	}
	return nil
}

func (s *shellTask) localShellRoute(launcher net.Conn, parent *attachment, req shellSwitchRequest) error {
	if s.hosted && runtime.GOOS == "windows" {
		return fmt.Errorf("Windows hosted shells do not support nested routes")
	}
	if req.Command != "sh" && req.Command != "attach" {
		return fmt.Errorf("invalid shell switch")
	}
	if !filepath.IsAbs(req.Directory) {
		return fmt.Errorf("child shell requires an absolute directory")
	}
	child, err := s.createRouteShell(req)
	if err != nil {
		return err
	}
	err = s.serveShellRoute(launcher, parent, req, child)
	if err != nil && req.Command == "sh" {
		child.session.CloseUnstarted()
	}
	return err
}

func (s *shellTask) serveShellRoute(launcher net.Conn, parent *attachment, config shellSwitchRequest, target *shellTask) error {
	confirmed := &shellRouteConfirmation{token: resourceToken(), result: make(chan error, 1)}
	var token string
	var route *shellRoute
	var cancel context.CancelFunc
	if err := s.session.Inspect(func(state tmux.Snapshot) error {
		if state.Active != parent.Attachment {
			return fmt.Errorf("parent attachment changed")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		for key, candidate := range s.shellRoutes {
			if s.hosted && candidate.target == target {
				token, route = key, candidate
				break
			}
		}
		if route == nil {
			var drain context.Context
			drain, cancel = context.WithCancel(context.Background())
			token = resourceToken()
			route = &shellRoute{target: target, drain: drain}
			if s.shellRoutes == nil {
				s.shellRoutes = make(map[string]*shellRoute)
			}
			s.shellRoutes[token] = route
		} else if route.confirmation != nil {
			return fmt.Errorf("child shell handoff already in progress")
		}
		route.confirmation = confirmed
		return nil
	}); err != nil {
		return err
	}
	defer func() {
		s.mu.Lock()
		if cancel != nil {
			delete(s.shellRoutes, token)
		} else if route.confirmation == confirmed {
			route.confirmation = nil
		}
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}()
	offer := message{Type: "shell_route", Action: config.Command, Token: token, HandoffToken: confirmed.token,
		Instance: target.record.UID, Name: target.taskName(), Hosted: target.hosted,
		NoEscape: config.NoEscape, NoLogin: config.NoLogin, NoProfile: config.NoProfile, Pinned: config.Pin, Argv: config.Argv}
	if err := parent.controlMessage(offer); err != nil {
		return err
	}
	timeout := 15 * time.Second
	if !s.hosted {
		timeout = 2 * time.Minute
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	// A short-lived program can exit after the client receives readiness but
	// before it confirms over the parent endpoint. The client reports that outcome.
	select {
	case err := <-confirmed.result:
		if err != nil {
			return err
		}
	case <-s.session.Done():
		return fmt.Errorf("parent shell exited")
	case <-timer.C:
		return fmt.Errorf("shell attachment timed out")
	}
	if launcher != nil {
		if err := writeMessage(launcher, message{Type: "handoff_accepted", SoftwareVersion: version}); err != nil {
			return err
		}
		_ = launcher.Close()
	}
	if cancel == nil || !s.hosted {
		return nil
	}
	select {
	case <-target.session.Done():
	case <-s.session.Done():
	}
	return nil
}

func handoffShell(o options) (bool, error) {
	socket, native := os.Getenv("SSHORE_SOCKET"), os.Getenv("SSHORE_LOCAL_SESSION")
	if socket == "" && native == "" || socket != "" && runtime.GOOS == "windows" ||
		!term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return false, nil
	}
	cwd := o.sshDirectory
	if cwd == "" {
		var err error
		if cwd, err = os.Getwd(); err != nil {
			return true, err
		}
	}
	var c net.Conn
	var err error
	if socket != "" {
		c, err = dialHostedTask(context.Background(), socket, requestTimeout)
	} else {
		c, _, err = openNativeShell(context.Background(), "", native)
	}
	if err != nil {
		return true, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Minute))
	req := &shellSwitchRequest{Directory: cwd, Environment: os.Environ(), Command: o.command, Instance: cmp.Or(o.instance, canonicalTaskUID(o.taskIdentity)),
		Name: o.session, StartupDirectory: o.startupDirectory, Argv: o.argv,
		Pin: o.pin, NoLogin: o.noLogin, NoProfile: o.noProfile, NoEscape: o.noEscape}
	reply, err := exchangeRouteRequest(c, message{Type: "shell_route_request", Switch: req})
	if err != nil {
		return true, err
	}
	if err := reply.peerError("shell daemon"); err != nil {
		return true, err
	}
	if reply.Type != "handoff_accepted" {
		return true, fmt.Errorf("unexpected shell switch response %q", reply.Type)
	}
	return true, nil
}

func (s *shellTask) confirmShellRoute(c net.Conn, request message) {
	if checkPeerVersion(request.SoftwareVersion, "client") != nil || request.Instance != s.record.UID {
		_ = writeMessage(c, message{Type: "error", Error: "parent shell instance changed"})
		return
	}
	s.mu.Lock()
	route := s.shellRoutes[request.Token]
	if route == nil {
		s.mu.Unlock()
		_ = writeMessage(c, message{Type: "error", Error: "shell route expired"})
		return
	}
	if route.confirmation == nil || route.confirmation.token != request.HandoffToken {
		s.mu.Unlock()
		_ = writeMessage(c, message{Type: "error", Error: "shell route confirmation expired"})
		return
	}
	var err error
	if request.Error != "" {
		err = errors.New(request.Error)
	}
	route.confirmation.result <- err
	route.confirmation = nil
	s.mu.Unlock()
	_ = writeMessage(c, message{Type: "route_confirmed"})
}

func (s *shellTask) createRouteShell(req shellSwitchRequest) (*shellTask, error) {
	if req.Command == "attach" {
		target := s.registry.shell(req.Instance)
		if target == nil || s.hosted && !target.hosted {
			return nil, fmt.Errorf("choose a registered shell on this host with sshore attach ID")
		}
		return target, nil
	}
	directory, err := shell.ResolveStartupDirectory(req.Directory, req.StartupDirectory)
	if err != nil {
		return nil, err
	}
	if s.hosted {
		return s.registry.registerHostedShell(hostedShellRequest{Directory: directory, Name: req.Name, Env: req.Environment, parent: s})
	}
	record := s.record
	record.Directory, record.Name = directory, req.Name
	env := daemonChildEnvironment(req.Environment, shell.EnvValue(s.environment, "SSHORE_STATE_DIR"))
	return s.registry.newShell(record, env, s, false)
}
