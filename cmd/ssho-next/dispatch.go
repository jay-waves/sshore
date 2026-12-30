package main

import (
	"encoding/gob"
	"errors"
	"io"
	"time"

	"github.com/jay-waves/sshore/internal/pty"
	"github.com/jay-waves/sshore/internal/term"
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
	if e.Op != "resume" && e.MachineID != "" && e.MachineID != w.machine {
		reply(e.peer, nil, errors.New("task belongs to another machine"))
		return
	}
	switch e.Op {
	case "list":
		reply(e.peer, w.inventory(), nil)
	case "visit", "kill", "pin", "child", "switch":
		reply(e.peer, nil, w.manage(e.frame))
	case "attach", "shell", "screen", "resume":
		var output io.Writer = e.peer
		if e.Remote {
			output = term.NewOutputWriter(e.peer)
		}
		v := &frontend{id: e.FrontendID, remote: e.Remote, LaunchContext: e.LaunchContext, Conn: e.peer, out: gob.NewEncoder(output), cols: e.Cols, rows: e.Rows}
		if err := w.open(v, e.frame); err != nil {
			v.send(frame{Op: "error", Data: []byte(err.Error())})
			v.Close()
			return
		}
		v.Command = nil // keyboard-created shells never repeat a startup command
		w.clients[e.peer] = v
	default:
		reply(e.peer, nil, errors.New("unknown operation"))
	}
}

var errBusy = errors.New("shell already attached")

// Only a fresh workspace may create a screen implicitly. A reconnect must
// resolve the original node, even if a newer screen is available.
func (w *workspace) open(v *frontend, f frame) error {
	switch f.Op {
	case "resume":
		s := w.shells[f.ID]
		if f.MachineID != w.machine || s == nil || !s.persistent() {
			return errors.New("original screen ended")
		}
		if s.top() != s || s.owner != nil && (s.owner.id != v.id || !s.active()) {
			return errors.New("original screen changed ownership or foreground")
		}
		return w.enter(v, s)
	case "attach":
		if f.ID != 0 {
			return w.enter(v, w.shells[f.ID])
		}
		if len(w.shells) == 0 {
			return w.start(v, true, v.LaunchContext)
		}
		s := w.latest(nil)
		if s == nil {
			return errBusy
		}
		return w.enter(v, s)
	default:
		return w.start(v, f.Op == "screen", v.LaunchContext)
	}
}

func (w *workspace) manage(f frame) error {
	id := f.ID
	if f.Source != 0 {
		id = f.Source
	}
	s := w.shells[id]
	if s == nil {
		return errors.New("unknown shell")
	}
	if f.Op == "kill" {
		return s.Cancel()
	}
	v := s.owner
	if !s.active() || v.parked {
		return errors.New("shell is not foreground")
	}
	switch f.Op {
	case "visit":
		if f.Visit == nil || v.remote && (len(f.Visit.Args) > 0 || f.Visit.Path != "") {
			return errors.New("use Ctrl+B s to choose a host on the frontend")
		}
		if v.remote {
			f.Visit.Directory = ""
		}
		if !v.send(frame{Op: "visit", TaskRef: TaskRef{w.machine, s.id}, Visit: f.Visit}) {
			return errors.New("frontend disconnected")
		}
	case "child":
		return w.start(v, f.Persistent, f.LaunchContext)
	case "switch":
		return w.enter(v, w.shells[f.ID])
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
	case "park":
		if f.Turn != v.turn || v.parked || s == nil || f.ID != s.id || f.MachineID != w.machine {
			v.send(frame{Op: "cancel-visit"})
			return nil
		}
		v.parked = true
		v.send(frame{Op: "parked", TaskRef: f.TaskRef})
		return nil
	case "focus":
		if !v.parked {
			return nil
		}
		v.parked = false
		if s == nil || f.ID != s.id || f.MachineID != w.machine {
			v.send(frame{Op: "broken"})
			return nil
		}
		v.send(frame{Op: "ready", TaskRef: f.TaskRef, Persistent: s.persistent(), Data: s.modes.Replay()})
		_ = s.Send(pty.Request{Signal: "WINCH"})
		return nil
	case "resize":
		v.cols, v.rows = f.Cols, f.Rows
		if s != nil {
			return s.Send(pty.Request{Cols: v.cols, Rows: v.rows})
		}
		return nil
	}
	if v.parked || f.Turn != v.turn {
		return nil
	}
	if s == nil {
		if f.ID == 0 && f.Op == "new" {
			return w.start(v, false, v.LaunchContext)
		}
		if f.ID == 0 && f.Op == "detach" {
			w.detach(v, 0)
		}
		return nil
	}
	if f.MachineID != w.machine || f.ID != s.id {
		return nil
	}
	switch f.Op {
	case "new":
		return w.start(v, false, v.LaunchContext)
	case "prev":
		if back := w.previous(s); back != nil {
			return w.enter(v, back)
		}
		return w.enter(v, w.latest(v))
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
