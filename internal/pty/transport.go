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
	wait, err := startWorker(cmd)
	if err != nil {
		in.Close()
		out.Close()
		return nil, err
	}
	conn := pipes{out, in, func() error {
		// Allow the worker to reap children and remove cgroups before forcing exit.
		timer := time.AfterFunc(5*time.Second, func() { cmd.Process.Kill() })
		defer timer.Stop()
		in.Close()
		out.Close()
		return wait()
	}}
	mux, err := yamux.Client(conn, config())
	if err != nil {
		conn.Close()
		return nil, err
	}
	return &Client{mux: mux}, nil
}

func (c *Client) Closed() bool { return c.mux.IsClosed() }

func (c *Client) Close() error { return c.mux.Close() }

// Only the client opens streams. Serialize each control/data pair so the
// server can accept them in order without a separate stream registry.
func (c *Client) NewSession() (*Session, error) {
	c.open.Lock()
	defer c.open.Unlock()
	s, err := pair(c.mux.OpenStream)
	if err != nil {
		c.Close()
		return nil, err
	}
	return &Session{streams: s}, nil
}

type streams struct {
	data    *yamux.Stream
	control *yamux.Stream
	enc     *gob.Encoder
	dec     *gob.Decoder
}

func pair(next func() (*yamux.Stream, error)) (*streams, error) {
	ctrl, err := next()
	if err != nil {
		return nil, err
	}
	data, err := next()
	if err != nil {
		ctrl.Close()
		return nil, err
	}
	return &streams{data, ctrl, gob.NewEncoder(ctrl), gob.NewDecoder(ctrl)}, nil
}

// Cancel sends control EOF but keeps reading until the worker acknowledges shutdown.
func (s *Session) Cancel() error { return s.control.Close() }

func (s *streams) Close() error {
	// Interrupt blocked reads/writes as well as sending FIN to the peer.
	now := time.Now()
	s.control.SetDeadline(now)
	s.data.SetDeadline(now)
	return errors.Join(s.control.Close(), s.data.Close())
}

func Serve(conn io.ReadWriteCloser, handle func(*WorkerSession)) error {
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
		wg.Go(func() { defer s.Close(); handle(&WorkerSession{s}) })
	}
}

type WorkerSession struct{ *streams }

func (s *WorkerSession) Data() io.ReadWriter { return s.data }
func (s *WorkerSession) Interrupt()          { s.data.SetWriteDeadline(time.Now()) }

func (s *WorkerSession) ReceiveStart() (Start, error) {
	var start Start
	err := s.dec.Decode(&start)
	return start, err
}
func (s *WorkerSession) Receive() (Request, error) {
	var r Request
	err := s.dec.Decode(&r)
	return r, err
}
func (s *WorkerSession) Notify(e Event) error { return s.enc.Encode(e) }

type Session struct {
	*streams
	mu      sync.Mutex
	pending *inspection
}

type inspection struct {
	done     chan struct{}
	deadline time.Time
	info     Info
}

func (s *Session) Write(b []byte) (int, error) {
	s.data.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return s.data.Write(b)
}

func (s *Session) CloseInput() error           { return s.data.Close() }
func (s *Session) Resize(cols, rows int) error { return s.enc.Encode(Request{Cols: cols, Rows: rows}) }
func (s *Session) Signal(name string) error    { return s.enc.Encode(Request{Signal: name}) }

// Inspect shares one outstanding query. Leave timed-out queries in place until
// Wait consumes their reply so a late report cannot satisfy a later request.
func (s *Session) Inspect() Info {
	s.mu.Lock()
	q := s.pending
	if q == nil {
		q = &inspection{done: make(chan struct{}), deadline: time.Now().Add(250 * time.Millisecond)}
		s.pending = q
		if err := s.enc.Encode(Request{Inspect: true}); err != nil {
			s.pending = nil
			s.mu.Unlock()
			return Info{}
		}
	}
	s.mu.Unlock()
	if remaining := time.Until(q.deadline); remaining > 0 {
		select {
		case <-q.done:
			return q.info
		case <-time.After(remaining):
		}
	}
	return Info{}
}

func (s *Session) report(info Info) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if q := s.pending; q != nil {
		q.info = info
		close(q.done)
		s.pending = nil
	}
}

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
func (s *Session) Wait(output io.Writer) (int, error) {
	drained := make(chan error, 1)
	go func() {
		_, err := io.Copy(output, s.data)
		if err != nil {
			s.Close()
		}
		drained <- err
	}()
	defer s.Close()
	defer s.report(Info{})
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
		s.report(e.Info)
	}
}
