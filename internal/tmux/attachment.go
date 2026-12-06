package tmux

import (
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jay-waves/sshore/internal/ipc"
	"github.com/jay-waves/sshore/internal/pty"
)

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

func (a *Attachment) ControlMessage(message ipc.Message) error {
	a.controlMu.Lock()
	defer a.controlMu.Unlock()
	if a.control == nil {
		return io.ErrClosedPipe
	}
	return ipc.WriteStream(a.control, message)
}

func (a *Attachment) ControlRead() (ipc.Message, error) {
	if a.control == nil {
		return ipc.Message{}, io.ErrClosedPipe
	}
	return ipc.ReadMessage(a.control)
}

// NextControlMessage handles liveness pulses before returning an attachment action.

func (a *Attachment) NextControlMessage() (ipc.Message, error) {
	for {
		if a.heartbeat {
			_ = a.SetControlReadDeadline(time.Now().Add(ipc.HeartbeatTimeout))
		}
		message, err := a.ControlRead()
		if err != nil {
			return message, err
		}
		if !a.heartbeat || message.Type != "pulse" {
			return message, nil
		}
		if err := a.ControlMessage(ipc.Message{Type: "alive"}); err != nil {
			return ipc.Message{}, err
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
		_ = a.ControlMessage(ipc.Message{Type: "sh_child_error", Error: err.Error()})
	}
}

func (a *Attachment) FinishExit(message ipc.Message) {
	message.TerminalOffset, message.OutputIncomplete = a.OutputStatus()
	_ = a.ControlMessage(message)
	select {
	case <-a.Done():
	case <-time.After(2 * time.Second):
		a.Close()
	}
}

func (a *Attachment) FinishDetach(message ipc.Message) error {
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
	onDetach func(ipc.Message) (bool, error), onControl func(ipc.Message) error,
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

func (t *Session) handleAttachmentControl(owner *Attachment, message ipc.Message) (bool, error) {
	switch message.Type {
	case "input_barrier":
		ready, err := owner.DrainInput(message.TerminalOffset)
		if err != nil || !ready {
			return true, err
		}
		return true, owner.ControlMessage(ipc.Message{Type: "input_drained"})
	case "redraw":
		t.Redraw(owner)
		return true, owner.ControlMessage(ipc.Message{Type: "redrawn"})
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
