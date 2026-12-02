package main

import (
	"errors"
	"fmt"
	"net"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/jay-waves/sshore/internal/pty"
	"github.com/jay-waves/sshore/internal/termui"
	"github.com/jay-waves/sshore/internal/tmux"
)

// shellTask is the daemon endpoint for a terminal session.
type shellTask struct {
	hostedState
	resourceApproval *resourceApproval
	handoff          *localHandoff
	mu               sync.Mutex // Protect daemon routes, protocol streams and approvals.
	session          *tmux.Session

	registry    *daemonTasks
	record      localShellRecord // Immutable after registration.
	environment []string
	hosted      bool
	frontends   map[*tmux.Attachment]*attachment // Keep protocol state through detach acknowledgement.
	terminals   map[string]*pendingTerminal
}

func (s *shellTask) taskName() string { return s.record.Name }

func (s *shellTask) snapshot() shellView {
	state := s.session.Snapshot()
	view := shellView{Owner: taskKey(state.OwnerID), Pinned: state.Pinned, PinUntil: state.PinUntil,
		Instance: state.ID, Name: state.Name, PID: state.PID, Shell: state.Process.Shell,
		Program: state.Process.ProgramLine != "", ProgramLine: state.Process.ProgramLine, State: state.State,
		DetachedAt: state.DetachedAt, Stopping: state.Stopping,
		Directory: state.Directory}
	if active := s.frontend(state.Active); active != nil {
		view.SourceHost = active.sourceHost
	}
	return view
}

func (s *shellTask) treeIdentity() string { return s.record.identity() }

func (s *shellTask) stopTask() error {
	return s.session.Stop("killed by sshore kill")
}

func (s *shellTask) serveTask(c net.Conn, m message) error {
	if s.hosted {
		return s.serveHostedIngress(c, m)
	}
	return s.serveLocalTask(c, m)
}

func (s *shellTask) serveCommand(c net.Conn, m message, extra func(*attachment, message) error) (bool, error) {
	var reply message
	switch m.Type {
	case "tree_hold":
		return true, s.holdTree(c, m)
	case "terminal_open":
		if err := checkPeerVersion(m.SoftwareVersion, "terminal client"); err != nil {
			return true, err
		}
		return true, s.offerTerminal(c, m.Compression)
	case "attach":
		if err := checkPeerVersion(m.SoftwareVersion, "client"); err != nil {
			return true, writeMessage(c, message{Type: "fatal", SoftwareVersion: version, Error: err.Error()})
		}
		return true, s.attach(c, m, extra)
	case "shell_owner":
		return true, s.serveOwner(c, m)
	case "where":
		if err := checkPeerVersion(m.SoftwareVersion, "requesting helper"); err != nil {
			return true, writeMessage(c, message{Type: "error", SoftwareVersion: version, Error: err.Error()})
		}
		location := s.where(nil)
		return true, writeMessage(c, message{Type: "where", SoftwareVersion: version, Location: &location})
	case "detach":
		if err := checkPeerVersion(m.SoftwareVersion, "client"); err != nil {
			return true, writeMessage(c, message{Type: "error", Error: err.Error()})
		}
		active, until, err := s.session.RequestDetach(time.Duration(m.TTLNanos))
		reply = message{Type: "pinned", PinUntil: until}
		if err == nil {
			if frontend := s.frontend(active); frontend != nil {
				err = frontend.controlMessage(message{Type: "detach_requested"})
			} else {
				err = fmt.Errorf("shell has no active attachment")
			}
		}
		if err != nil {
			reply = message{Type: "error", Error: err.Error()}
		}
	default:
		return false, nil
	}
	return true, writeMessage(c, reply)
}

func shellSize(m message) pty.Size {
	return pty.Size{Cols: max(m.Cols, 1), Rows: max(m.Rows, 1)}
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
	termui.Log(s.registry.log, canonicalTaskCode(s.treeIdentity()), termui.Info, "Shell exited (code %d): %s", exit.Code, cleanText(reason))
	if p := s.frontend(active); p != nil {
		p.finishExit(message{
			Type: "exit", Code: exit.Code, Reason: reason,
			DaemonShutdown: s.registry.isShuttingDown(),
			RetainedShells: s.retainedChildren(),
		})
	}
}
