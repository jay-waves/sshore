package main

import (
	"encoding/gob"
	"errors"
	"net"
	"time"

	"github.com/jay-waves/sshore/internal/pty"
)

func (w *workspace) request(e event) {
	if v := w.clients[e.peer]; v != nil {
		if err := w.input(v, e.frame); err != nil {
			v.send(frame{Op: "error", Data: []byte(err.Error())})
		}
		return
	}
	if e.Op == "lost" {
		return
	}
	switch e.Op {
	case "list", "tree":
		reply(e.peer, w.inventory(e.Op == "tree"), nil)
	case "kill", "pin", "child", "switch":
		reply(e.peer, nil, w.manage(e.frame))
	case "attach", "sh", "shell", "screen", "resume":
		v := &frontend{Conn: e.peer, out: gob.NewEncoder(e.peer), cols: e.Cols, rows: e.Rows, workspace: e.Op == "resume" || e.Op == "attach" && e.ID == 0}
		if err := w.open(v, e.frame); err != nil {
			reply(e.peer, nil, err)
			return
		}
		w.clients[e.peer] = v
	default:
		reply(e.peer, nil, errors.New("unknown operation"))
	}
}

var errBusy = errors.New("shell tree already attached")

// Only a fresh workspace may create a screen implicitly. A reconnect must
// resolve the original node, even if a newer screen is available.
func (w *workspace) open(v *frontend, f frame) error {
	if !v.workspace {
		if f.Op == "attach" {
			return w.enter(v, w.find(f.ID))
		}
		return w.start(v, f.Op == "screen")
	}
	s := w.last
	if f.Op == "resume" {
		s = w.find(f.ID)
		if s == nil || !s.persistent() {
			return errors.New("original screen ended")
		}
	} else if s == nil {
		if len(w.shells) != 0 {
			return errBusy
		}
		return w.start(v, true)
	}
	if w.owner(s) != nil {
		return errBusy
	}
	if !v.focus(s) {
		return net.ErrClosed
	}
	return nil
}

func (w *workspace) manage(f frame) error {
	id := f.ID
	if f.Parent != 0 {
		id = f.Parent
	}
	s := w.find(id)
	if s == nil {
		return errors.New("unknown shell")
	}
	if f.Op == "kill" {
		return s.Cancel()
	}
	v := w.owner(s)
	if v == nil || v.current != s {
		return errors.New("shell is not foreground")
	}
	switch f.Op {
	case "child":
		return w.start(v, f.Persistent)
	case "switch":
		if s.parent != nil && s.parent.id == f.ID {
			return w.previous(v)
		}
		return w.enter(v, w.find(f.ID))
	case "pin":
		w.detach(v, f.TTL)
	}
	return nil
}

func (w *workspace) input(v *frontend, f frame) error {
	s := v.current
	switch f.Op {
	case "lost":
		w.leave(v)
		return nil
	case "pulse":
		v.send(frame{Op: "pulse"})
		return nil
	case "resize":
		v.cols, v.rows = f.Cols, f.Rows
		if s != nil {
			return s.Send(pty.Request{Cols: v.cols, Rows: v.rows})
		}
		return nil
	}
	if s == nil {
		if f.ID == 0 && f.Op == "new" {
			return w.start(v, false)
		}
		if f.ID == 0 && f.Op == "detach" {
			w.detach(v, 0)
		}
		return nil
	}
	if f.ID != s.id {
		return nil
	}
	switch f.Op {
	case "new":
		return w.start(v, false)
	case "prev":
		return w.previous(v)
	case "detach":
		w.detach(v, 0)
	case "redraw":
		return s.Send(pty.Request{Signal: "WINCH"})
	case "":
		s.Data.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, err := s.Data.Write(f.Data)
		return err
	}
	return nil
}
