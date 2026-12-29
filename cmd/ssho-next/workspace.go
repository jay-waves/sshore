package main

import (
	"encoding/gob"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/pty"
)

// The event loop owns all links. Only the focused node has a frontend.
// Walking parents determines ownership, admission and the return destination.
type workspace struct {
	worker  *pty.Client
	events  chan<- event
	done    <-chan struct{}
	shells  []*shell
	clients map[net.Conn]*frontend
	serial  int
	last    *shell
}

type frontend struct {
	net.Conn
	out        *gob.Encoder
	current    *shell
	cols, rows int
	workspace  bool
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

func root(s *shell) *shell {
	for s != nil && s.parent != nil {
		s = s.parent
	}
	return s
}
func (s *shell) persistent() bool { return s.screen || root(s).screen }

func (w *workspace) find(id int) *shell {
	for _, s := range w.shells {
		if s.id == id {
			return s
		}
	}
	return nil
}
func (w *workspace) owner(s *shell) *frontend {
	if s == nil {
		return nil
	}
	r := root(s)
	for _, v := range w.clients {
		if root(v.current) == r {
			return v
		}
	}
	return nil
}

func (v *frontend) focus(s *shell) bool {
	if !v.send(frame{Op: "ready", ID: s.id, Persistent: s.persistent(), Data: s.modes.Replay()}) {
		return false
	}
	v.current = s
	s.kept = false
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
	s := &shell{Session: session, id: w.serial, parent: v.current, screen: screen || v.workspace, events: w.events, done: w.done, reports: make(chan pty.Info, 1)}
	w.shells = append(w.shells, s)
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
	if other := w.owner(s); other != nil && other != v {
		return errBusy
	}
	if s.parent != nil && s.parent != v.current {
		return fmt.Errorf("attach through parent %08x", s.parent.id)
	}
	old := v.current
	if old != nil && root(old) == s {
		return errors.New("cannot adopt an ancestor")
	}
	if !v.focus(s) {
		return net.ErrClosed
	}
	if s.parent == nil {
		s.parent = old
	}
	return nil
}

func (w *workspace) previous(v *frontend) error {
	if p := v.current.parent; p != nil {
		v.focus(p)
		return nil
	}
	for _, s := range slices.Backward(w.shells) {
		if s.parent == v.current || s.parent == nil && w.owner(s) == nil {
			return w.enter(v, s)
		}
	}
	return errors.New("no available shell")
}

func (w *workspace) remove(s *shell, cancel bool) {
	if w.find(s.id) != s {
		return
	}
	if s.expiry != nil {
		s.expiry.Stop()
	}
	if cancel {
		s.Cancel()
	}
	if w.last == s {
		w.last = s.parent
	}
	w.shells = slices.DeleteFunc(w.shells, func(n *shell) bool { return n == s })
	var orphan *shell
	for _, child := range slices.Clone(w.shells) {
		if child.parent != s {
			continue
		}
		child.parent = nil
		if child.screen || child.kept {
			orphan = child
		} else {
			w.remove(child, true)
		}
	}
	for _, v := range w.clients {
		if v.current != s {
			continue
		}
		v.current = nil
		if s.parent != nil && w.find(s.parent.id) == s.parent {
			v.focus(s.parent)
		} else if v.workspace && orphan != nil {
			v.focus(orphan)
		} else {
			v.send(frame{Op: "idle"})
		}
	}
}

func (w *workspace) output(e event) {
	s := e.source
	switch e.Op {
	case "expire":
		if s.kept && s.until == e.until {
			w.remove(s, true)
		}
	case "exit":
		w.remove(s, false)
	default:
		s.modes.Observe(e.Data)
		for _, v := range w.clients {
			if v.current == s {
				v.send(frame{Data: e.Data})
				break
			}
		}
	}
}

func (w *workspace) leave(v *frontend) {
	delete(w.clients, v.Conn)
	v.Close()
	if s := v.current; s != nil {
		r := root(s)
		if r.screen || r.kept {
			w.last = s
		} else {
			w.remove(r, true)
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
	s.kept = true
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
	if v.workspace {
		v.send(frame{Op: "detached", ID: s.id})
		w.leave(v)
		return
	}
	if s.parent != nil {
		v.focus(s.parent)
		return
	}
	w.last = s
	v.current = nil
	v.send(frame{Op: "idle", Data: fmt.Appendf(nil, "%08x", s.id)})
}

func (w *workspace) inventory(tree bool) []byte {
	var list strings.Builder
	for _, s := range w.shells {
		status := "waiting"
		switch v := w.owner(s); {
		case v != nil && v.current == s:
			status = "attached"
		case s.screen:
			status = "screen"
		case s.kept:
			status = "kept until next attach"
		}
		if tree {
			if s.parent != nil {
				fmt.Fprintf(&list, "%08x -> ", s.parent.id)
			}
			fmt.Fprintf(&list, "%08x  %s\n", s.id, status)
		} else {
			fmt.Fprintf(&list, "%08x  %s  %s\n", s.id, status, s.foreground())
		}
	}
	if tree {
		fmt.Fprintf(&list, "%d shells\n", len(w.shells))
	}
	return []byte(list.String())
}
