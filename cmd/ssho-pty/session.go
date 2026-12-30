package main

import (
	"errors"
	"io"
	"os"

	"github.com/jay-waves/sshore/internal/pty"
)

type launch struct {
	Config
	term, id, home     string
	args               []string
	noLogin, noProfile bool
}

func terminalSize(cols, rows int) Size {
	if cols < 1 || rows < 1 || cols > 32767 || rows > 32767 {
		return Size{}
	}
	return Size{uint16(cols), uint16(rows)}
}

func exitEvent(err error) pty.Event {
	e := pty.Event{Exited: true}
	if err == nil {
		return e
	}
	var exit interface{ ExitCode() int }
	if errors.As(err, &exit) && exit.ExitCode() >= 0 {
		e.Code = exit.ExitCode()
	} else {
		e.Code, e.Error = 255, err.Error()
	}
	return e
}

func startTerminal(r pty.Start) (*Terminal, error) {
	l := launch{term: r.Term, id: r.ID, home: r.Home, noLogin: r.NoLogin, noProfile: r.NoProfile}
	l.Env, l.Dir = r.Env, r.Directory
	l.Size = terminalSize(r.Cols, r.Rows)
	if l.Size.Cols == 0 {
		return nil, os.ErrInvalid
	}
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

// Input EOF leaves output readable. Control EOF cancels this session.
func serveSession(s *pty.WorkerSession) {
	r, err := s.ReceiveStart()
	if err != nil {
		return
	}
	t, err := startTerminal(r)
	if err != nil {
		s.Notify(pty.Event{Error: err.Error()})
		return
	}
	defer t.Close()
	report := func() error {
		dir, fg := t.Inspect()
		return s.Notify(pty.Event{Info: pty.Info{PID: t.PID(), Shell: t.Name(), Directory: dir, Foreground: fg}})
	}
	if report() != nil {
		return
	}
	done := t.pump(s.Data())
	requests := make(chan pty.Request)
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		defer close(requests)
		for {
			q, err := s.Receive()
			if err != nil {
				return
			}
			select {
			case requests <- q:
			case <-stopped:
				return
			}
		}
	}()
	for {
		select {
		case err := <-done:
			s.Notify(exitEvent(err))
			return
		case q, ok := <-requests:
			switch {
			case !ok:
				s.Interrupt()
				t.Close()
				<-done
				s.Notify(pty.Event{Exited: true, Code: 1})
				return
			case q.Inspect:
				if report() != nil {
					return
				}
			case q.Signal != "":
				_ = t.Signal(q.Signal)
			default:
				_ = t.Resize(terminalSize(q.Cols, q.Rows))
			}
		}
	}
}

func (t *Terminal) pump(ch io.ReadWriter) <-chan error {
	go func() {
		if _, err := io.Copy(t, ch); err == nil {
			t.CloseWrite()
		}
	}()
	// A slow reader must not block input, signals or child reaping.
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(ch, t)
		if err != nil {
			t.Close()
			done <- err
			return
		}
		done <- t.Wait()
	}()
	return done
}
