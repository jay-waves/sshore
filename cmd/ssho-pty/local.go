package main

import (
	"io"
	"os"
	"time"

	"github.com/jay-waves/sshore/internal/ptyipc"
)

type localChannel struct {
	io.ReadWriter
	session *ptyipc.Session
}

func (l launch) local(s *ptyipc.Session) {
	r, err := s.ReceiveStart()
	if err != nil {
		return
	}
	ch := localChannel{s.Data, s}
	l.Size = terminalSize(r.Cols, r.Rows)
	l.id, l.term, l.Dir, l.home, l.hosted = r.ID, r.Term, r.Directory, r.Home, r.HostedExecutable
	l.noLogin, l.noProfile = l.noLogin || r.NoLogin, l.noProfile || r.NoProfile
	l.metadata = true
	// Match the managed session's SSH ECHO mode.
	l.Modes = "\x35\x00\x00\x00\x01\x00"
	var command string
	if len(r.Command) > 0 {
		command, l.args = r.Command[0], r.Command[1:]
		if command == "" {
			ch.started(os.ErrInvalid)
			return
		}
	}
	l.run(ch, command)
}

// The first process report acknowledges a successful local launch.
func (c localChannel) started(err error) error {
	if err != nil {
		return c.session.Notify(ptyipc.Event{Error: err.Error()})
	}
	return nil
}
func (c localChannel) report(i processInfo) error {
	return c.session.Notify(ptyipc.Event{Info: ptyipc.Info{PID: i.pid, Shell: i.shell, Directory: i.directory, Foreground: i.foreground}})
}
func (c localChannel) receive() (request, error) {
	r, err := c.session.Receive()
	return request{size: terminalSize(r.Cols, r.Rows), signal: r.Signal, inspect: r.Inspect}, err
}
func (c localChannel) interrupt() { c.session.Data.SetWriteDeadline(time.Now()) }
func (c localChannel) exit(status exitStatus) {
	e := ptyipc.Event{Exited: true, Code: status.code}
	if status.err != nil {
		e.Error = status.err.Error()
	}
	c.session.Notify(e)
}
