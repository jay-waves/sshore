package tmux

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/ipc"
	"github.com/jay-waves/sshore/internal/term"
)

var ErrTerminalEndpoint = errors.New("terminal endpoint expired or already claimed")

type terminalEndpoint struct {
	net.Conn
	output io.Writer
	done   chan struct{}
	once   sync.Once
}

func (t *terminalEndpoint) Write(p []byte) (int, error) { return t.output.Write(p) }

func (t *terminalEndpoint) Close() error {
	var err error
	t.once.Do(func() {
		err = t.Conn.Close()
		close(t.done)
	})
	return err
}

func (t *Session) OfferTerminal(conn net.Conn, codec, version string) error {
	if codec != "" && codec != term.OutputCodec {
		return fmt.Errorf("unsupported terminal compression %q", codec)
	}
	state := t.Snapshot()
	if state.State == StateExited || state.Stopping {
		return ErrEnded
	}
	terminal := &terminalEndpoint{Conn: conn, output: conn, done: make(chan struct{})}
	if codec != "" {
		terminal.output = term.NewOutputWriter(conn)
	}
	token := rand.Text()
	t.guard.Lock()
	if t.exited() || t.stoppingLocked() {
		t.guard.Unlock()
		return ErrEnded
	}
	if len(t.endpoints) >= 8 {
		t.guard.Unlock()
		return errors.New("too many pending terminal endpoints")
	}
	if t.endpoints == nil {
		t.endpoints = make(map[string]*terminalEndpoint)
	}
	t.endpoints[token] = terminal
	t.guard.Unlock()
	defer func() {
		t.guard.Lock()
		if t.endpoints[token] == terminal {
			delete(t.endpoints, token)
		}
		t.guard.Unlock()
		_ = terminal.Close()
	}()
	timer := time.AfterFunc(5*time.Second, func() {
		if expired := t.takeTerminal(token); expired != nil {
			_ = expired.Close()
		}
	})
	defer timer.Stop()
	if err := ipc.WriteStream(conn, ipc.Message{Type: "terminal_ready", SoftwareVersion: version, Token: token, Compression: codec}); err != nil {
		return err
	}
	select {
	case <-terminal.done:
	case <-t.Done():
	}
	return nil
}

func (t *Session) ClaimTerminal(token string) (TerminalStream, error) {
	if terminal := t.takeTerminal(token); terminal != nil {
		return terminal, nil
	}
	return nil, ErrTerminalEndpoint
}

func (t *Session) takeTerminal(token string) *terminalEndpoint {
	t.guard.Lock()
	defer t.guard.Unlock()
	terminal := t.endpoints[token]
	delete(t.endpoints, token)
	return terminal
}
