package main

import (
	"encoding/gob"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/account"
	"github.com/jay-waves/sshore/internal/pty"
)

// Only the daemon event loop mutates domains and frontend bindings.
type workspace struct {
	worker  *pty.Client
	events  chan<- event
	done    <-chan struct{}
	shells  map[uint32]*shell
	clients map[net.Conn]*frontend
	machine string
}

type frontend struct {
	turn uint64
	id   string
	LaunchContext
	net.Conn
	out            *gob.Encoder
	current        *shell
	parked, remote bool
	cols, rows     int
}

func (v *frontend) send(f frame) bool {
	switch f.Op {
	case "ready", "idle", "broken":
		v.turn++
		f.Turn = v.turn
	}
	v.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if v.out.Encode(f) != nil {
		v.Close()
		return false
	}
	return true
}

func reply(c net.Conn, data []byte, err error) {
	defer c.Close()
	f := frame{Op: "ok", Data: data}
	if err != nil {
		f.Op = "error"
		f.Data = []byte(err.Error())
	}
	(&frontend{Conn: c, out: gob.NewEncoder(c)}).send(f)
}

func (s *shell) active() bool { return s.owner != nil && s.owner.current == s }

func (s *shell) available(v *frontend) bool {
	return s != nil && s.top() == s && !s.active() && (s.owner == nil || s.owner == v)
}

func (w *workspace) latest(v *frontend) *shell {
	var best *shell
	for _, s := range w.shells {
		if !s.available(v) {
			continue
		}
		if best == nil || s.touched.After(best.touched) {
			best = s
		}
	}
	return best
}

func (w *workspace) start(v *frontend, screen bool, launch LaunchContext) error {
	session, err := w.worker.NewSession()
	if err != nil {
		return err
	}
	id := account.TaskNumber(account.ShellKind)
	for w.shells[id] != nil {
		id = account.TaskNumber(account.ShellKind)
	}
	_, err = session.Start(pty.Start{Command: launch.Command, NoLogin: launch.NoLogin, NoProfile: launch.NoProfile, Directory: launch.Directory, Env: launch.Env, Home: os.Getenv("SSHO_HOME"), ID: fmt.Sprintf("%08x", id), Cols: v.cols, Rows: v.rows, Term: "xterm-256color"})
	if err != nil {
		session.Close()
		return err
	}
	s := &shell{Session: session, id: id, screen: screen, events: w.events, done: w.done, reports: make(chan pty.Info, 1)}
	new(domain).push(s)
	w.shells[s.id] = s
	go s.wait()
	if err := w.enter(v, s); err != nil {
		w.remove(s, nil)
		return err
	}
	return nil
}

func (w *workspace) enter(v *frontend, s *shell) error {
	if s == nil {
		return errors.New("unknown shell")
	}
	if s == v.current {
		return nil
	}
	if (v.current == nil || s.domain != v.current.domain) && !s.available(v) {
		return errBusy
	}
	// A failed write must leave both stacks unchanged. Only this event loop
	// can process the next command, so linking after the write is atomic to peers.
	persistent := s.persistent()
	if from := v.current; from != nil && from.back != s.id {
		persistent = persistent || from.persistent()
	}
	if !v.send(frame{Op: "ready", TaskRef: TaskRef{w.machine, s.id}, Persistent: persistent, Data: s.modes.Replay()}) {
		return net.ErrClosed
	}
	w.link(v.current, s)
	v.current = s
	s.owner = v
	s.touched = time.Now()
	s.until = time.Time{}
	if s.expiry != nil {
		s.expiry.Stop()
		s.expiry = nil
	}
	_ = s.Send(pty.Request{Cols: v.cols, Rows: v.rows})
	_ = s.Send(pty.Request{Signal: "WINCH"})
	return nil
}

// Return exactly one step. A dead or occupied weak link ends navigation.
func (w *workspace) restore(v *frontend, back *shell, idle frame) {
	v.current = nil
	if v.parked {
		return
	}
	if back.available(v) {
		_ = w.enter(v, back)
		return
	}
	idle.Op = "idle"
	v.send(idle)
}

func (w *workspace) remove(s *shell, result *frame) {
	if w.shells[s.id] != s {
		return
	}
	back := w.previous(s)
	top := s.top()
	for _, item := range s.cut().stack {
		delete(w.shells, item.id)
		if item.expiry != nil {
			item.expiry.Stop()
		}
		if result == nil || item != s {
			item.Cancel()
		}
	}
	if top.active() {
		var idle frame
		if result != nil {
			idle.Code = result.Code
			idle.Failure = result.Failure
		}
		w.restore(top.owner, back, idle)
	}
}

func (w *workspace) output(e event) {
	s := e.source
	switch e.Op {
	case "expire":
		if s.owner == nil && s.until == e.until {
			w.remove(s, nil)
		}
	case "exit":
		w.remove(s, &e.frame)
	default:
		s.modes.Observe(e.Data)
		if s.active() && !s.owner.parked {
			s.owner.send(frame{Data: e.Data})
		}
	}
}

func (w *workspace) leave(v *frontend) {
	delete(w.clients, v.Conn)
	v.Close()
	for _, s := range w.shells {
		if s.stack[0] != s || s.owner != v {
			continue
		}
		s.owner = nil
		if !s.persistent() {
			w.remove(s, nil)
		}
	}
}

func (w *workspace) detach(v *frontend, ttl time.Duration) {
	s := v.current
	if s == nil {
		v.send(frame{Op: "detached"})
		w.leave(v)
		return
	}
	back := w.previous(s)
	s.cut()
	if ttl > 0 && !s.screen {
		until := time.Now().Add(ttl)
		s.until = until
		s.expiry = time.AfterFunc(ttl, func() {
			select {
			case w.events <- event{source: s, until: until, frame: frame{Op: "expire"}}:
			case <-w.done:
			}
		})
	}
	s.owner = nil
	s.touched = time.Now()
	w.restore(v, back, frame{Data: fmt.Appendf(nil, "%08x", s.id)})
}

func (w *workspace) inventory() []byte {
	var list strings.Builder
	for _, id := range slices.Sorted(maps.Keys(w.shells)) {
		s := w.shells[id]
		status := "background"
		switch {
		case s.active():
			status = "attached"
		case s.owner == nil && !s.persistent():
			status = "kept until next attach"
		case s.owner == nil:
			status = "detached"
		}
		if s.screen {
			status += " screen"
		} else if s.persistent() {
			status += " retained"
		}
		fmt.Fprintf(&list, "shell/%08x  %s  %s\n", id, status, s.foreground())
	}
	fmt.Fprintf(&list, "%d shells\n", len(w.shells))
	return []byte(list.String())
}
