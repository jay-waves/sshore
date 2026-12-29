package main

import (
	"crypto/subtle"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/pty"
	"github.com/jay-waves/sshore/internal/term"
)

type frame struct {
	Op  string
	TTL time.Duration

	Data           []byte
	ID, Cols, Rows int
}

type event struct {
	frame
	peer      net.Conn
	source    *shell
	acceptErr error
	until     time.Time
}

type shell struct {
	*pty.Session
	until        time.Time
	id           int
	screen, kept bool
	expiry       *time.Timer
	reports      chan pty.Info
	modes        term.InputState
	events       chan<- event
	done         <-chan struct{}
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
	_, _ = s.Wait(s, func(i pty.Info) {
		select {
		case s.reports <- i:
		default:
		}
	})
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
	managed := false
	find := func(id int) *shell {
		for _, s := range shells {
			if s.id == id {
				return s
			}
		}
		return nil
	}
	release := func(s *shell) {
		shells = slices.DeleteFunc(shells, func(v *shell) bool { return v == s })
		if s.expiry != nil {
			s.expiry.Stop()
		}
		if s == current {
			current = nil
		}
	}
	stop := func(s *shell) { release(s); s.Cancel() }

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
		if peer != nil {
			s.kept = false
			s.until = time.Time{}
			if s.expiry != nil {
				s.expiry.Stop()
				s.expiry = nil
			}
		}
		if peer == nil {
			return
		}
		send(frame{Op: "ready", ID: s.id, Data: s.modes.Replay()})
		_ = s.Send(pty.Request{Cols: cols, Rows: rows})
		_ = s.Send(pty.Request{Signal: "WINCH"})
	}
	for e := range events {
		if s := e.source; s != nil {
			if e.Op == "expire" {
				if s.kept && s.until == e.until && find(s.id) == s {
					stop(s)
				}
			} else if e.Op == "exit" {
				active := s == current
				release(s)
				if active && peer != nil {
					if len(shells) > 0 {
						focus(shells[len(shells)-1])
					} else {
						send(frame{Op: "idle"})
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
			reply := func(op, text string) {
				e.peer.SetWriteDeadline(time.Now().Add(time.Second))
				gob.NewEncoder(e.peer).Encode(frame{Op: op, Data: []byte(text)})
				e.peer.Close()
			}
			target := find(e.ID)
			switch e.Op {
			case "shutdown":
				send(frame{Op: "shutdown"})
				reply("ok", "")
				return nil
			case "list":
				var list strings.Builder
				for _, s := range shells {
					status := "waiting"
					switch {
					case peer != nil && s == current:
						status = "attached"
					case s.screen:
						status = "screen"
					case s.kept:
						status = "kept until next attach"
					}
					fmt.Fprintf(&list, "%08x  %s  %s\n", s.id, status, s.foreground())
				}
				reply("ok", list.String())
				continue
			case "kill", "pin":
				if target == nil {
					reply("error", "unknown shell")
					continue
				}
				if e.Op == "kill" {
					if target == current {
						target.Cancel()
					} else {
						stop(target)
					}
				} else {
					if target != current || peer == nil {
						reply("error", "shell is not attached")
						continue
					}
					target.kept = true
					if e.TTL > 0 {
						until := time.Now().Add(e.TTL)
						target.until = until
						target.expiry = time.AfterFunc(e.TTL, func() {
							select {
							case events <- event{source: target, until: until, frame: frame{Op: "expire"}}:
							case <-done:
							}
						})
					}
					send(frame{Op: "detached", ID: target.id})
					drop()
				}
				reply("ok", "")
				continue
			case "attach", "sh", "shell", "screen":
			default:
				e.peer.Close()
				continue
			}
			if peer != nil {
				reply("error", "workspace already attached")
				continue
			}
			if e.ID != 0 && target == nil {
				reply("error", "unknown shell")
				continue
			}
			peer = e.peer
			out = gob.NewEncoder(peer)
			cols, rows = e.Cols, e.Rows
			managed = e.Op != "attach" || e.ID != 0
			if e.Op == "attach" {
				if target == nil {
					target = current
				}
				if target == nil && len(shells) > 0 {
					target = shells[len(shells)-1]
				}
				if target != nil {
					focus(target)
					continue
				}
			}
			current = nil
			if e.Op == "screen" {
				e.Op = "new-screen"
			} else {
				e.Op = "new"
			}
		}
		switch e.Op {
		case "lost":
			if managed && current != nil && !current.screen && !current.kept {
				stop(current)
			}
			drop()
			continue
		case "detach":
			if current != nil {
				current.kept = true
				if managed {
					send(frame{Op: "idle", Data: []byte(fmt.Sprintf("%08x", current.id))})
					current = nil
					continue
				}
			}
			send(frame{Op: "detached", ID: e.ID})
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
			if (e.Op != "new" && e.Op != "new-screen") || e.ID != 0 {
				continue
			}
		} else if current.id != e.ID {
			continue
		}
		switch e.Op {
		case "new", "new-screen":
			session, err := worker.NewSession()
			if err == nil {
				id++
				_, err = session.Start(pty.Start{Home: os.Getenv("SSHO_HOME"), ID: fmt.Sprintf("%08x", id), Cols: cols, Rows: rows, Term: "xterm-256color"})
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
			s := &shell{screen: e.Op == "new-screen", reports: make(chan pty.Info, 1), Session: session, id: id, events: events, done: done}
			shells = append(shells, s)
			go s.wait()
			focus(s)
		case "redraw":
			_ = current.Send(pty.Request{Signal: "WINCH"})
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

func (s *shell) foreground() string {
	if s.Send(pty.Request{Inspect: true}) == nil {
		select {
		case info := <-s.reports:
			return info.Foreground
		case <-time.After(250 * time.Millisecond):
		}
	}
	return ""
}
