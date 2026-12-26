package main

import (
	"errors"
	"os"
	"time"

	"github.com/jay-waves/sshore/internal/ptyipc"
	"github.com/jay-waves/sshore/internal/sys"
)

func (l launch) local(s *ptyipc.Session) {
	start, err := s.ReceiveStart()
	if err != nil {
		return
	}
	t, err := l.startLocal(start)
	if err != nil {
		s.Notify(ptyipc.Event{Error: err.Error()})
		return
	}
	defer t.Close()
	report := func() error {
		dir, fg := t.Inspect()
		return s.Notify(ptyipc.Event{Info: ptyipc.Info{PID: t.PID(), Shell: t.Name(), Directory: dir, Foreground: fg}})
	}
	if report() != nil {
		return
	}
	done := t.pump(s.Data)
	// The control stream stays open after stdin EOF. Closing it cancels the job.
	requests := make(chan ptyipc.Request)
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		defer close(requests)
		for {
			r, err := s.Receive()
			if err != nil {
				return
			}
			select {
			case requests <- r:
			case <-stopped:
				return
			}
		}
	}()
	for {
		select {
		case r, ok := <-requests:
			if !ok {
				// Wake a writer blocked on an exhausted data window before reaping.
				s.Data.SetWriteDeadline(time.Now())
				t.Close()
				<-done
				s.Notify(ptyipc.Event{Exited: true, Code: 1})
				return
			}
			switch {
			case r.Inspect:
				if report() != nil {
					return
				}
			case r.Signal != "":
				t.Signal(r.Signal)
			default:
				if size, err := localSize(r.Cols, r.Rows); err == nil {
					t.Resize(size)
				}
			}
		case err := <-done:
			e := ptyipc.Event{Exited: true}
			if err != nil {
				var exit interface{ ExitCode() int }
				if _, sig := sys.ExitSignal(err); sig != 0 || !errors.As(err, &exit) {
					e.Error = err.Error()
				} else {
					e.Code = exit.ExitCode()
				}
			}
			s.Notify(e)
			return
		}
	}
}

func localSize(cols, rows int) (Size, error) {
	if cols < 1 || rows < 1 || cols > 32767 || rows > 32767 {
		return Size{}, os.ErrInvalid
	}
	return Size{uint16(cols), uint16(rows)}, nil
}

func (l launch) startLocal(r ptyipc.Start) (*Terminal, error) {
	size, err := localSize(r.Cols, r.Rows)
	if err != nil {
		return nil, err
	}
	l.Size = size
	l.id, l.term, l.Dir, l.home, l.hosted = r.ID, r.Term, r.Directory, r.Home, r.HostedExecutable
	l.noLogin, l.noProfile = l.noLogin || r.NoLogin, l.noProfile || r.NoProfile
	// Match the managed session's SSH ECHO mode.
	l.Modes = "\x35\x00\x00\x00\x01\x00"
	var command string
	if len(r.Command) > 0 {
		command, l.args = r.Command[0], r.Command[1:]
		if command == "" {
			return nil, os.ErrInvalid
		}
	}
	if err := l.prepare(command); err != nil {
		return nil, err
	}
	return Start(l.Config)
}
