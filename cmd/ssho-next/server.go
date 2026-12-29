package main

import (
	"crypto/subtle"
	"encoding/gob"
	"errors"
	"io"
	"net"
	"slices"
	"time"

	"github.com/jay-waves/sshore/internal/pty"
	"github.com/jay-waves/sshore/internal/term"
)

type frame struct {
	Op             string
	Data           []byte
	ID, Cols, Rows int
}

type event struct {
	frame
	peer      net.Conn
	source    *shell
	acceptErr error
}

type shell struct {
	*pty.Session
	id     int
	modes  term.InputState
	events chan<- event
	done   <-chan struct{}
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
	_, _ = s.Wait(s, nil)
	select {
	case s.events <- event{source: s, frame: frame{Op: "exit"}}:
	case <-s.done:
	}
}

func serve(l net.Listener, key string, worker *pty.Client) error {
	events := make(chan event)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				select {
				case events <- event{acceptErr: err}:
				case <-done:
				}
				return
			}
			go func() {
				defer c.Close()
				c.SetReadDeadline(time.Now().Add(5 * time.Second))
				token := make([]byte, len(key))
				if _, err := io.ReadFull(c, token); err != nil || subtle.ConstantTimeCompare(token, []byte(key)) != 1 {
					return
				}
				c.SetReadDeadline(time.Time{})
				dec := gob.NewDecoder(c)
				for {
					var f frame
					err := dec.Decode(&f)
					if err != nil {
						f = frame{Op: "lost"}
					}
					select {
					case events <- event{peer: c, frame: f}:
					case <-done:
						return
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()

	// Only this loop owns the foreground selection and the wire encoder.
	var peer net.Conn
	var out *gob.Encoder
	var shells []*shell
	var current *shell
	var cols, rows, id int
	drop := func() {
		if peer != nil {
			peer.Close()
			peer = nil
		}
	}
	defer drop()
	send := func(f frame) {
		if peer == nil {
			return
		}
		peer.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if out.Encode(f) != nil {
			drop()
		}
	}
	focus := func(s *shell) {
		current = s
		if peer == nil {
			return
		}
		send(frame{Op: "ready", ID: s.id, Data: s.modes.Replay()})
		_ = s.Send(pty.Request{Cols: cols, Rows: rows})
		_ = s.Send(pty.Request{Signal: "WINCH"})
	}
	for e := range events {
		if s := e.source; s != nil {
			if e.Op == "exit" {
				shells = slices.DeleteFunc(shells, func(v *shell) bool { return v == s })
				if s == current {
					current = nil
					if len(shells) == 0 {
						send(frame{Op: "idle"})
					} else {
						focus(shells[len(shells)-1])
					}
				}
			} else {
				s.modes.Observe(e.Data)
				if s == current {
					send(frame{Data: e.Data})
				}
			}
			continue
		}
		if e.peer == nil {
			err := e.acceptErr
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		if e.peer != peer {
			if peer != nil || e.Op != "attach" {
				e.peer.Close()
				continue
			}
			peer = e.peer
			out = gob.NewEncoder(peer)
			cols, rows = e.Cols, e.Rows
			if current != nil {
				focus(current)
				continue
			}
			e.Op = "new"
		}
		switch e.Op {
		case "lost":
			drop()
			continue
		case "detach":
			send(frame{Op: "detached"})
			drop()
			continue
		case "resize":
			cols, rows = e.Cols, e.Rows
			if current != nil {
				_ = current.Send(pty.Request{Cols: cols, Rows: rows})
			}
			continue
		}
		// A delayed keystroke must never reach the next foreground shell.
		if current == nil {
			if e.Op != "new" || e.ID != 0 {
				continue
			}
		} else if current.id != e.ID {
			continue
		}
		switch e.Op {
		case "new":
			session, err := worker.NewSession()
			if err == nil {
				id++
				_, err = session.Start(pty.Start{Cols: cols, Rows: rows, Term: "xterm-256color"})
				if err != nil {
					session.Close()
				}
			}
			if err != nil {
				if current == nil {
					send(frame{Op: "idle"})
				}
				send(frame{Op: "error", Data: []byte(err.Error())})
				continue
			}
			s := &shell{Session: session, id: id, events: events, done: done}
			shells = append(shells, s)
			go s.wait()
			focus(s)
		case "prev":
			i := slices.Index(shells, current)
			focus(shells[(i+len(shells)-1)%len(shells)])
		case "":
			current.Data.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := current.Data.Write(e.Data); err != nil {
				drop()
			}
		}
	}
	return nil
}
