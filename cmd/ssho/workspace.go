package main

import (
	"cmp"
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

// Only the daemon event loop mutates domains and frontend bindings.
type workspace struct {
	workerPath string
	worker     *pty.Client
	tasks      *daemonTasks
	events     chan event
	done       chan struct{}
	shells     map[uint32]*shell
	clients    map[net.Conn]*frontend
	machine    string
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
	session, err := w.newSession()
	if err != nil {
		return err
	}
	w.tasks.mu.Lock()
	id, err := w.tasks.admitLocked(TaskShell, 0)
	if !v.remote {
		launch.Env = w.tasks.withImportsLocked(launch.Env)
	}
	w.tasks.mu.Unlock()
	if err != nil {
		session.Close()
		return err
	}
	info, err := session.Start(pty.Start{Command: launch.Command, NoLogin: launch.NoLogin, NoProfile: launch.NoProfile, Directory: launch.Directory, Env: launch.Env, Home: os.Getenv("SSHO_HOME"), ID: id.String(), Cols: v.cols, Rows: v.rows, Term: "xterm-256color"})
	if err != nil {
		session.Close()
		return err
	}
	s := &shell{Session: session, info: info, program: strings.Join(launch.Command, " "), hosted: v.remote, id: uint32(id), screen: screen, events: w.events, done: w.done, reports: make(chan pty.Info, 1)}
	new(domain).push(s)
	w.tasks.mu.Lock()
	if w.tasks.draining {
		w.tasks.mu.Unlock()
		session.Close()
		return errDaemonDraining
	}
	w.tasks.insertLocked(id, s)
	w.tasks.mu.Unlock()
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
	if !v.send(frame{Op: "ready", Program: s.program != "", TaskRef: TaskRef{w.machine, s.id}, Persistent: persistent, Data: s.modes.Replay()}) {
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
	w.report(v)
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
	w.report(v)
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
		w.tasks.mu.Lock()
		w.tasks.removeLocked(TaskID(item.id))
		w.tasks.mu.Unlock()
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

// Snapshot stack membership in one turn. PTY queries run outside the event loop.
func (w *workspace) snapshot(prefix string, inspect bool) []Shell {
	var rows []Shell
	var sources []*shell
	w.apply(func() {
		for _, root := range w.shells {
			if root.stack[0] != root {
				continue
			}
			for i, s := range root.stack {
				id := TaskID(s.id)
				if !strings.HasPrefix(id.String(), prefix) {
					continue
				}
				row := s.summary(w.machine, i)
				row.PID, row.ProgramLine, row.Directory = s.info.PID, s.program, s.info.Directory
				rows = append(rows, row)
				sources = append(sources, s)
			}
		}
	})
	if inspect {
		for i, s := range sources {
			if rows[i].ProgramLine == "" {
				info := s.inspect()
				rows[i].Foreground = cleanText(info.Foreground)
				rows[i].Directory = cmp.Or(info.Directory, rows[i].Directory)
			}
		}
	}
	return rows
}

func (w *workspace) newSession() (*pty.Session, error) {
	if w.worker == nil || w.worker.Closed() {
		worker, err := pty.Dial(w.workerPath, nil, os.Stderr)
		if err != nil {
			return nil, err
		}
		w.worker = worker
	}
	return w.worker.NewSession()
}

// Remote history contains only hosted task metadata. Paths and arguments stay here.
func (w *workspace) report(v *frontend) {
	if !v.remote {
		return
	}
	f := frame{Op: "history", TaskRef: TaskRef{MachineID: w.machine}}
	if v.current != nil {
		f.ID = v.current.id
	}
	for _, s := range w.shells {
		if !s.hosted {
			continue
		}
		f.Observed = append(f.Observed, s.summary(w.machine, slices.Index(s.stack, s)))
	}
	v.send(f)
}

func (s *shell) summary(machine string, position int) Shell {
	state := taskWaiting
	if s.active() {
		state = taskActive
	} else if s.available(nil) {
		state = taskDetached
	}
	return Shell{MachineID: machine, Instance: TaskID(s.id), Stack: TaskID(s.stack[0].id), Position: position,
		Name: s.info.Shell, State: state, Hosted: s.hosted, Screen: s.screen,
		Pinned: s.screen || s.owner == nil && !s.persistent(), PinUntil: s.until, DetachedAt: s.touched}
}
