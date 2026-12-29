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

	"github.com/jay-waves/sshore/internal/pty"
)

// The daemon owns lifetimes, not navigation. A background session can move
// to a different frontend. Only its current owner can end it by disconnecting.
type workspace struct {
	worker  *pty.Client
	events  chan<- event
	done    <-chan struct{}
	shells  map[int]*shell
	clients map[net.Conn]*frontend
	serial  int
}

type frontend struct {
	net.Conn
	out        *gob.Encoder
	current    *shell
	cols, rows int
}

func (v *frontend) send(f frame) bool {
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

func (w *workspace) latest(v *frontend) *shell {
	var best *shell
	for _, s := range w.shells {
		if s.active() || s.owner != nil && s.owner != v {
			continue
		}
		if best == nil || s.touched.After(best.touched) {
			best = s
		}
	}
	return best
}

func (v *frontend) focus(s *shell) bool {
	if !v.send(frame{Op: "ready", ID: s.id, Persistent: s.screen, Data: s.modes.Replay()}) {
		return false
	}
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
	return true
}

func (w *workspace) start(v *frontend, screen bool) error {
	session, err := w.worker.NewSession()
	if err != nil {
		return err
	}
	w.serial++
	_, err = session.Start(pty.Start{Home: os.Getenv("SSHO_HOME"), ID: fmt.Sprintf("%08x", w.serial), Cols: v.cols, Rows: v.rows, Term: "xterm-256color"})
	if err != nil {
		session.Close()
		return err
	}
	s := &shell{Session: session, id: w.serial, screen: screen, events: w.events, done: w.done, reports: make(chan pty.Info, 1)}
	w.shells[s.id] = s
	go s.wait()
	if !v.focus(s) {
		w.remove(s, true)
		return net.ErrClosed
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
	if s.active() {
		return errBusy
	}
	if !v.focus(s) {
		return net.ErrClosed
	}
	return nil
}

func (w *workspace) remove(s *shell, cancel bool) {
	if w.shells[s.id] != s {
		return
	}
	delete(w.shells, s.id)
	if s.expiry != nil {
		s.expiry.Stop()
	}
	if cancel {
		s.Cancel()
	}
	if s.active() {
		v := s.owner
		v.current = nil
		v.send(frame{Op: "idle"})
	}
}

func (w *workspace) output(e event) {
	s := e.source
	switch e.Op {
	case "expire":
		if s.owner == nil && s.until == e.until {
			w.remove(s, true)
		}
	case "exit":
		w.remove(s, false)
	default:
		s.modes.Observe(e.Data)
		if s.active() {
			s.owner.send(frame{Data: e.Data})
		}
	}
}

func (w *workspace) leave(v *frontend) {
	delete(w.clients, v.Conn)
	v.Close()
	for _, s := range w.shells {
		if s.owner != v {
			continue
		}
		s.owner = nil
		if !s.screen {
			w.remove(s, true)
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
	v.current = nil
	s.owner = nil
	s.touched = time.Now()
	v.send(frame{Op: "idle", Data: fmt.Appendf(nil, "%08x", s.id)})
}

func (w *workspace) inventory() []byte {
	var list strings.Builder
	for _, id := range slices.Sorted(maps.Keys(w.shells)) {
		s := w.shells[id]
		status := "background"
		switch {
		case s.active():
			status = "attached"
		case s.owner == nil && !s.screen:
			status = "kept until next attach"
		case s.owner == nil:
			status = "detached"
		}
		if s.screen {
			status += " screen"
		}
		fmt.Fprintf(&list, "%08x  %s  %s\n", id, status, s.foreground())
	}
	fmt.Fprintf(&list, "%d shells\n", len(w.shells))
	return []byte(list.String())
}
