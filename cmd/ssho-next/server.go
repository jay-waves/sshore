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
	"github.com/jay-waves/sshore/internal/shellcmd"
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
	Host, Path, Op     string
	Args               []string
	ID                 uint32
	NoLogin, NoProfile bool
}

type frame struct {
	Breakaway            *shellcmd.Breakaway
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
	peer      net.Conn
	source    *shell
	acceptErr error
	until     time.Time
}

type shell struct {
	*pty.Session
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

func serve(l net.Listener, key, machine string, worker *pty.Client) error {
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
				dec := gob.NewDecoder(c)
				first := true
				for {
					var f frame
					err := dec.Decode(&f)
					if first && err == nil && f.Op == "breakaway" && f.Breakaway != nil {
						f.Breakaway.Serve(c)
						return
					}
					if first || f.Remote {
						first = false
						if f.Remote {
							c.SetReadDeadline(time.Now().Add(peerTimeout))
						} else {
							c.SetReadDeadline(time.Time{})
						}
					}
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

	hub := workspace{machine: machine, shells: make(map[uint32]*shell), worker: worker, events: events, done: done, clients: make(map[net.Conn]*frontend)}
	defer func() {
		for c := range hub.clients {
			c.Close()
		}
	}()
	for e := range events {
		switch {
		case e.acceptErr != nil:
			if errors.Is(e.acceptErr, net.ErrClosed) {
				return nil
			}
			return e.acceptErr
		case e.source != nil:
			hub.output(e)
		case e.Op == "shutdown":
			for _, v := range hub.clients {
				v.send(frame{Op: "shutdown"})
			}
			reply(e.peer, nil, nil)
			return nil
		default:
			hub.request(e)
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
