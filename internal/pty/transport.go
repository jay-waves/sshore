// Package pty connects the daemon and its child PTY worker over private inherited pipes.
package pty

import (
	"encoding/gob"
	"errors"
	"io"
	"os/exec"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

type Start struct {
	Env                                         []string
	ID, Term, Directory, Home, HostedExecutable string
	Cols, Rows                                  int
	Command                                     []string
	NoLogin, NoProfile                          bool
}

type Info struct {
	PID                          int
	Shell, Directory, Foreground string
}

type Request struct {
	Cols, Rows int
	Signal     string
	Inspect    bool
}

type Event struct {
	Info   Info
	Exited bool
	Code   int
	Error  string
}

type pipes struct {
	io.Reader
	io.Writer
	close func() error
}

func (p pipes) Close() error { return p.close() }

func config() *yamux.Config {
	c := yamux.DefaultConfig()
	// A command can keep producing output indefinitely after stdin EOF.
	c.StreamCloseTimeout = 0
	c.EnableKeepAlive = false
	return c
}

type Client struct {
	mux  *yamux.Session
	open sync.Mutex
}

func Dial(path string, env []string, stderr io.Writer) (*Client, error) {
	cmd := exec.Command(path, "--stdio")
	cmd.Env, cmd.Stderr = env, stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	conn := pipes{out, in, func() error {
		// Allow the worker to reap children and remove cgroups before forcing exit.
		timer := time.AfterFunc(5*time.Second, func() { cmd.Process.Kill() })
		defer timer.Stop()
		in.Close()
		out.Close()
		return cmd.Wait()
	}}
	mux, err := yamux.Client(conn, config())
	if err != nil {
		conn.Close()
		return nil, err
	}
	return &Client{mux: mux}, nil
}

func (c *Client) Closed() bool {return c.mux.IsClosed()}

func (c *Client) Close() error { return c.mux.Close() }

// Only the client opens streams. Serialize each control/data pair so the
// server can accept them in order without a separate stream registry.
func (c *Client) NewSession() (*Session, error) {
	c.open.Lock()
	defer c.open.Unlock()
	s, err := pair(c.mux.OpenStream)
	if err != nil {
		c.Close()
	}
	return s, err
}

type Session struct {
	Data    *yamux.Stream
	control *yamux.Stream
	enc     *gob.Encoder
	dec     *gob.Decoder
}

func pair(next func() (*yamux.Stream, error)) (*Session, error) {
	ctrl, err := next()
	if err != nil {
		return nil, err
	}
	data, err := next()
	if err != nil {
		ctrl.Close()
		return nil, err
	}
	return &Session{data, ctrl, gob.NewEncoder(ctrl), gob.NewDecoder(ctrl)}, nil
}

// Cancel sends control EOF but keeps reading until the worker acknowledges shutdown.
func (s *Session) Cancel() error { return s.control.Close() }

func (s *Session) Close() error {
	// Interrupt blocked reads/writes as well as sending FIN to the peer.
	now := time.Now()
	s.control.SetDeadline(now)
	s.Data.SetDeadline(now)
	return errors.Join(s.control.Close(), s.Data.Close())
}

func Serve(conn io.ReadWriteCloser, handle func(*Session)) error {
	mux, err := yamux.Server(conn, config())
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	defer mux.Close()
	for {
		s, err := pair(mux.AcceptStream)
		// A final stream FIN can hit the closed peer before the reader sees EOF.
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, yamux.ErrSessionShutdown) {
			return nil
		}
		if err != nil {
			return err
		}
		wg.Go(func() { defer s.Close(); handle(s) })
	}
}

func (s *Session) ReceiveStart() (Start, error) {
	var start Start
	err := s.dec.Decode(&start)
	return start, err
}
func (s *Session) Receive() (Request, error) {
	var r Request
	err := s.dec.Decode(&r)
	return r, err
}
func (s *Session) Notify(e Event) error { return s.enc.Encode(e) }
func (s *Session) Send(r Request) error { return s.enc.Encode(r) }

func (s *Session) Start(start Start) (Info, error) {
	if err := s.enc.Encode(start); err != nil {
		return Info{}, err
	}
	var e Event
	if err := s.dec.Decode(&e); err != nil {
		return Info{}, err
	}
	if e.Error != "" {
		return Info{}, errors.New(e.Error)
	}
	if e.Info.PID <= 0 {
		return Info{}, errors.New("missing PTY process information")
	}
	return e.Info, nil
}

// Wait consumes control events independently of terminal backpressure. The
// final status can arrive before the last buffered bytes reach the caller.
func (s *Session) Wait(output io.Writer, report func(Info)) (int, error) {
	drained := make(chan error, 1)
	go func() {
		_, err := io.Copy(output, s.Data)
		if err != nil {
			s.Close()
		}
		drained <- err
	}()
	defer s.Close()
	for {
		var e Event
		if err := s.dec.Decode(&e); err != nil {
			s.Close()
			<-drained
			return 255, err
		}
		if e.Exited {
			if err := <-drained; err != nil {
				return 255, err
			}
			if e.Error != "" {
				return 255, errors.New(e.Error)
			}
			return e.Code, nil
		}
		if report != nil {
			report(e.Info)
		}
	}
}
