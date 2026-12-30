package main

import (
	"encoding/gob"
	"io"
	"net"
	"slices"
	"time"

	"github.com/jay-waves/sshore/internal/ssh"

	"github.com/jay-waves/sshore/internal/pty"
	"github.com/jay-waves/sshore/internal/term"
)

const heartbeat = 20 * time.Second
const peerTimeout = 3*heartbeat + 5*time.Second

type TaskRef struct {
	MachineID string
	ID        uint32
}

type LaunchContext struct {
	Command            []string
	NoLogin, NoProfile bool
	Directory          string
	Env                []string
}

type destination struct {
	StartDir           string
	NoEscape           bool
	Directory          string
	Host, Op           string
	Expected           *ssh.Destination
	Args               []string
	ID                 uint32
	NoLogin, NoProfile bool
}

type frame struct {
	Program              bool
	route                *Connection
	Observed             []Shell
	Turn                 uint64 // per-connection foreground change, independent of task identity
	redirected, noEscape bool
	Code                 int
	Failure              string
	FrontendID           string // stable only across retries of one SSH attachment
	Visit                *destination
	returnOnIdle         bool // frontend only
	LaunchContext
	Op                 string
	Source             uint32
	Persistent, Remote bool
	TTL                time.Duration

	Data []byte
	TaskRef
	Cols, Rows int
}

type event struct {
	frame
	peer   net.Conn
	source *shell
	run    func()
	until  time.Time
}

type shell struct {
	*pty.Session
	info    pty.Info
	program string
	hosted  bool
	*domain
	touched time.Time
	until   time.Time
	id      uint32
	screen  bool
	expiry  *time.Timer
	reports chan pty.Info
	modes   term.InputState
	events  chan<- event
	done    <-chan struct{}
}

func (s *shell) Write(b []byte) (int, error) {
	select {
	case s.events <- event{source: s, frame: frame{Data: slices.Clone(b)}}:
		return len(b), nil
	case <-s.done:
		return 0, io.ErrClosedPipe
	}
}

func (s *shell) wait() {
	code, err := s.Wait(s, func(i pty.Info) {
		select {
		case s.reports <- i:
		default:
		}
	})
	result := frame{Op: "exit", Code: code}
	if err != nil {
		result.Failure = err.Error()
	}
	select {
	case s.events <- event{source: s, frame: result}:
	case <-s.done:
	}
}

func (w *workspace) serve(c net.Conn) {
	dec := gob.NewDecoder(c)
	for {
		var f frame
		err := dec.Decode(&f)
		if err != nil {
			f = frame{Op: "lost"}
		}
		if f.Remote {
			c.SetReadDeadline(time.Now().Add(peerTimeout))
		} else {
			c.SetReadDeadline(time.Time{})
		}
		select {
		case w.events <- event{peer: c, frame: f}:
		case <-w.done:
			return
		}
		if err != nil {
			return
		}
	}
}

func newWorkspace(tasks *daemonTasks, machine, workerPath string) *workspace {
	w := &workspace{tasks: tasks, workerPath: workerPath, machine: machine, events: make(chan event), done: make(chan struct{}), clients: make(map[net.Conn]*frontend), shells: make(map[uint32]*shell)}
	go w.loop()
	return w
}

func (w *workspace) loop() {
	defer func() {
		if w.worker != nil {
			w.worker.Close()
		}
	}()
	for {
		select {
		case <-w.done:
			return
		case e := <-w.events:
			switch {
			case e.run != nil:
				e.run()
			case e.source != nil:
				w.output(e)
			default:
				w.request(e)
			}
		}
	}
}

func (s *shell) stopTask() error { return s.Cancel() }

func (s *shell) inspect() pty.Info {
	if s.Send(pty.Request{Inspect: true}) == nil {
		select {
		case info := <-s.reports:
			return info
		case <-time.After(250 * time.Millisecond):
		}
	}
	return pty.Info{}
}

// Run a short metadata operation on the same loop as navigation.
func (w *workspace) apply(run func()) {
	ready := make(chan struct{})
	select {
	case w.events <- event{run: func() { run(); close(ready) }}:
		<-ready
	case <-w.done:
	}
}
func (w *workspace) shutdown() {
	w.apply(func() {
		for _, v := range w.clients {
			v.send(frame{Op: "shutdown"})
		}
	})
}
