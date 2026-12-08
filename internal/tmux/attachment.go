package tmux

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jay-waves/sshore/internal/ipc"
	"github.com/jay-waves/sshore/internal/pty"
	"github.com/jay-waves/sshore/internal/shellproto"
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
	if err := shellproto.WriteStream(conn, shellproto.Message{Type: "terminal_ready", SoftwareVersion: version, Token: token, Compression: codec}); err != nil {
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

// Attachment owns a terminal byte stream and its delivered input/output offsets.
type Attachment struct {
	terminal      TerminalStream
	done          chan struct{}
	closeOnce     sync.Once
	outputMu      sync.Mutex
	outputBytes   uint64
	outputErr     error
	inputBytes    atomic.Uint64
	inputProgress chan struct{}
	input         *inputLease
	inputDone     chan struct{}
	release       func() (Detachment, error)
	control       ControlStream
	controlMu     sync.Mutex
	heartbeat     bool
	SourceHost    string
	CanApprove    bool
}

// TerminalStream is an already connected terminal channel. A write deadline
// bounds delivery to a frontend that stops reading.
type TerminalStream interface {
	io.ReadWriteCloser
	SetWriteDeadline(time.Time) error
}

type ControlStream = ipc.ControlStream

func NewAttachment(terminal TerminalStream) *Attachment {
	return &Attachment{terminal: terminal, done: make(chan struct{}), inputProgress: make(chan struct{}, 1)}
}

func (a *Attachment) SetControlStream(control ControlStream) { a.control = control }

func (a *Attachment) ControlMessage(message shellproto.Message) error {
	a.controlMu.Lock()
	defer a.controlMu.Unlock()
	if a.control == nil {
		return io.ErrClosedPipe
	}
	return shellproto.WriteStream(a.control, message)
}

func (a *Attachment) ControlRead() (shellproto.Message, error) {
	if a.control == nil {
		return shellproto.Message{}, io.ErrClosedPipe
	}
	return shellproto.ReadMessage(a.control)
}

// NextControlMessage handles liveness pulses before returning an attachment action.

func (a *Attachment) NextControlMessage() (shellproto.Message, error) {
	for {
		if a.heartbeat {
			_ = a.SetControlReadDeadline(time.Now().Add(shellproto.HeartbeatTimeout))
		}
		message, err := a.ControlRead()
		if err != nil {
			return message, err
		}
		if !a.heartbeat || message.Type != "pulse" {
			return message, nil
		}
		if err := a.ControlMessage(shellproto.Message{Type: "alive"}); err != nil {
			return shellproto.Message{}, err
		}
	}
}

func (a *Attachment) SetControlReadDeadline(deadline time.Time) error {
	if a.control == nil {
		return io.ErrClosedPipe
	}
	return a.control.SetReadDeadline(deadline)
}

func (a *Attachment) ChildResult(err error) {
	if err != nil {
		_ = a.ControlMessage(shellproto.Message{Type: "sh_child_error", Error: err.Error()})
	}
}

func (a *Attachment) FinishExit(message shellproto.Message) {
	message.TerminalOffset, message.OutputIncomplete = a.OutputStatus()
	_ = a.ControlMessage(message)
	select {
	case <-a.Done():
	case <-time.After(2 * time.Second):
		a.Close()
	}
}

func (a *Attachment) FinishDetach(message shellproto.Message) error {
	if err := a.ControlMessage(message); err != nil {
		return err
	}
	_ = a.SetControlReadDeadline(time.Now().Add(2 * time.Second))
	ack, err := a.ControlRead()
	if err != nil {
		return err
	}
	if ack.Type != "bye" {
		return fmt.Errorf("expected bye in detach handshake, received %s", ack.Type)
	}
	return nil
}

func (t *Session) ServeAttachment(owner *Attachment,
	onDetach func(shellproto.Message) (bool, error), onControl func(shellproto.Message) error,
) error {
	for {
		request, err := owner.NextControlMessage()
		if err != nil {
			return err
		}
		if request.Type == "detach" {
			finished, err := onDetach(request)
			if finished || err != nil {
				return err
			}
			continue
		}
		handled, err := t.handleAttachmentControl(owner, request)
		if err != nil {
			return err
		}
		if handled {
			continue
		}
		if err := onControl(request); err != nil {
			return err
		}
	}
}

func (t *Session) handleAttachmentControl(owner *Attachment, message shellproto.Message) (bool, error) {
	switch message.Type {
	case "input_barrier":
		ready, err := owner.DrainInput(message.TerminalOffset)
		if err != nil || !ready {
			return true, err
		}
		return true, owner.ControlMessage(shellproto.Message{Type: "input_drained"})
	case "redraw":
		t.Redraw(owner)
		return true, nil
	default:
		return false, nil
	}
}

func (a *Attachment) Done() <-chan struct{} { return a.done }

func (a *Attachment) Close() {
	a.closeOnce.Do(func() {
		close(a.done)
		if a.control != nil {
			_ = a.control.Close()
		}
		if a.terminal != nil {
			_ = a.terminal.Close()
		}
	})
}

// Disconnect closes the channel and waits for the session to release input.
func (a *Attachment) Disconnect() (Detachment, error) {
	a.Close()
	if a.release == nil {
		return Detachment{}, nil
	}
	detached, err := a.release()
	<-a.inputDone
	return detached, err
}

func (a *Attachment) OutputStatus() (offset uint64, incomplete bool) {
	a.outputMu.Lock()
	defer a.outputMu.Unlock()
	return a.outputBytes, a.outputErr != nil
}

// DrainInput waits for bytes accepted by the PTY. A timeout leaves the barrier
// unacknowledged so the client can still detach and report uncertainty.
func (a *Attachment) DrainInput(offset uint64) (bool, error) {
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for a.inputBytes.Load() < offset {
		select {
		case <-a.inputProgress:
		case <-a.Done():
			return false, io.ErrClosedPipe
		case <-timer.C:
			return false, nil
		}
	}
	return true, nil
}

func (a *Attachment) Output(data []byte) error {
	a.outputMu.Lock()
	defer a.outputMu.Unlock()
	if a.outputErr != nil {
		return a.outputErr
	}
	_ = a.terminal.SetWriteDeadline(time.Now().Add(5 * time.Second))
	err := writeFull(a.terminal, data)
	_ = a.terminal.SetWriteDeadline(time.Time{})
	if err != nil {
		a.outputErr = err
		_ = a.terminal.Close()
		return err
	}
	a.outputBytes += uint64(len(data))
	return nil
}

func (t *Session) startInput(a *Attachment) {
	a.inputDone = make(chan struct{})
	a.release = sync.OnceValues(func() (Detachment, error) { return t.Detach(a, nil) })
	input := a.input
	go func() {
		defer close(a.inputDone)
		a.readInput(input)
		select {
		case <-a.Done():
			// A dead terminal channel releases input even without a control loop.
			_, _ = a.release()
		default:
		}
	}()
}

func (a *Attachment) readInput(input *inputLease) {
	buf := make([]byte, 32*1024)
	for {
		n, err := a.terminal.Read(buf)
		if n > 0 {
			if e := writeFull(input, buf[:n]); e != nil {
				if !input.stopped.Load() {
					a.Close()
				}
				return
			}
			a.inputBytes.Add(uint64(n))
			select {
			case a.inputProgress <- struct{}{}:
			default:
			}
		}
		if err != nil {
			a.Close()
			return
		}
	}
}

type inputLease struct {
	terminal *pty.Terminal
	claim    *reservation
	mu       sync.Mutex
	stopped  atomic.Bool
}

func (l *inputLease) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped.Load() {
		return 0, os.ErrClosed
	}
	return l.terminal.Write(p)
}
func (l *inputLease) Stop() error {
	l.stopped.Store(true)
	err := l.terminal.SetWriteDeadline(time.Now())
	// A device without usable cancellation cannot safely transfer input ownership.
	if err != nil {
		_ = l.terminal.Close()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil {
		return err
	}
	return l.terminal.SetWriteDeadline(time.Time{})
}

func writeFull(w io.Writer, data []byte) error {
	for len(data) != 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}
