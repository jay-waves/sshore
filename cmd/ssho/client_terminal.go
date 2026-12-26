package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	xterm "golang.org/x/term"

	"github.com/jay-waves/sshore/internal/term"
)

const terminalCloseGrace = 2 * time.Second

type terminalReadBuffer [32 * 1024]byte

var terminalReadBuffers = sync.Pool{New: func() any { return new(terminalReadBuffer) }}

func watchAttachmentHeartbeat(abort func(), emit func(clientEvent)) (func(clientEvent), func()) {
	replies := make(chan struct{}, 1)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		timeout := time.NewTimer(heartbeatTimeout)
		defer timeout.Stop()
		for {
			select {
			case <-stop:
				return
			case <-replies:
				timeout.Reset(heartbeatTimeout)
			case <-timeout.C:
				// A forwarded channel has no usable deadline and its Close
				// cannot wake a read when the SSH peer is unreachable.
				abort()
				return
			}
		}
	}()
	return func(e clientEvent) {
			if e.m != nil && e.m.Type == "alive" {
				select {
				case replies <- struct{}{}:
				default:
				}
				return
			}
			emit(e)
		}, func() {
			close(stop)
			<-done
		}
}

// Drain the terminal tail before publishing a confirmed exit. A data-stream
// failure can truncate the tail without invalidating the control frame.
func readAttachmentEvents(ctx context.Context, control attachmentControl, terminal io.Reader, emit func(clientEvent)) {
	var outputBytes atomic.Uint64
	outputProgress := make(chan struct{}, 1)
	outputDone := make(chan struct{})
	go func() {
		for {
			m, err := readMessage(control)
			if err != nil {
				emit(clientEvent{err: err, transportLost: true})
				return
			}
			var exit shellExit
			if m.Type == "exit" {
				if err := m.decode(&exit); err != nil {
					emit(clientEvent{err: err, transportLost: true})
					return
				}
			}
			if m.Type == "exit" && outputBytes.Load() < exit.TerminalOffset {
				deadline := time.NewTimer(5 * time.Second)
			drain:
				for outputBytes.Load() < exit.TerminalOffset {
					select {
					case <-outputProgress:
						deadline.Reset(5 * time.Second)
					case <-deadline.C:
						break drain
					case <-outputDone:
						break drain
					case <-ctx.Done():
						deadline.Stop()
						return
					}
				}
				deadline.Stop()
			}
			outputIncomplete := m.Type == "exit" && (exit.OutputIncomplete || outputBytes.Load() < exit.TerminalOffset)
			emit(clientEvent{m: &m, exit: exit, outputIncomplete: outputIncomplete})
			if m.Type == "exit" || m.Type == "detached" || m.Type == "fatal" {
				return
			}
		}
	}()
	go func() {
		defer close(outputDone)
		for {
			buf := terminalReadBuffers.Get().(*terminalReadBuffer)
			n, e := terminal.Read(buf[:])
			if n > 0 {
				emit(clientEvent{output: buf, outputLen: n})
				outputBytes.Add(uint64(n))
				select {
				case outputProgress <- struct{}{}:
				default:
				}
			} else {
				terminalReadBuffers.Put(buf)
			}
			if e != nil {
				// The control stream can still have a confirmed exit in
				// flight when a relay closes the terminal connection.
				_ = control.SetReadDeadline(time.Now().Add(terminalCloseGrace))
				return
			}
		}
	}()
}

// Redirected attachments forward bytes without the interactive command console.
func relayRedirectedTerminal(ctx context.Context, control attachmentControl, terminal io.ReadWriter) (int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	fd := int(os.Stdin.Fd())
	if xterm.IsTerminal(fd) {
		state, err := xterm.MakeRaw(fd)
		if err != nil {
			return 1, err
		}
		defer xterm.Restore(fd, state)
	}
	events := make(chan clientEvent, 32)
	emit := func(event clientEvent) {
		select {
		case events <- event:
		case <-ctx.Done():
			if event.output != nil {
				terminalReadBuffers.Put(event.output)
			}
		}
	}
	readAttachmentEvents(ctx, control, terminal, emit)
	go func() {
		// PTYs have no stdin half-close. Leave the terminal attached on EOF.
		_, _ = io.Copy(terminal, os.Stdin)
	}()
	for {
		select {
		case <-ctx.Done():
			return 1, ctx.Err()
		case event := <-events:
			switch {
			case event.output != nil:
				err := writeFull(os.Stdout, event.output[:event.outputLen])
				terminalReadBuffers.Put(event.output)
				if err != nil {
					return 1, err
				}
			case event.err != nil:
				return 1, event.err
			case event.m != nil && event.m.Type == "exit":
				if event.outputIncomplete {
					return event.exit.Code, fmt.Errorf("final terminal output was incomplete")
				}
				return event.exit.Code, nil
			case event.m != nil && event.m.Type == "fatal":
				return 1, peerError(*event.m, "shell daemon")
			}
		}
	}
}

type clientInputBatch struct {
	keys       []term.KeyEvent
	written    chan<- uint64
	generation uint64
}

type clientInputQueue struct {
	batches    chan clientInputBatch
	generation atomic.Uint64 // Odd while the attachment's input is locked.
}

func newClientInputQueue(size int) *clientInputQueue {
	return &clientInputQueue{batches: make(chan clientInputBatch, size)}
}

func (q *clientInputQueue) offer(keys []term.KeyEvent, written chan<- uint64) bool {
	select {
	case q.batches <- clientInputBatch{keys: keys, written: written, generation: q.generation.Load()}:
		return true
	default:
		return false
	}
}

// Only the attachment loop enqueues input. Discard pending batches to make
// room for the detach marker even if the terminal writer is stalled.
func (q *clientInputQueue) lock() {
	q.generation.Add(1)
	for {
		select {
		case <-q.batches:
		default:
			return
		}
	}
}

func (q *clientInputQueue) unlock() { q.generation.Add(1) }

// The writer serializes bytes and shortcuts. A detach marker reports the
// offset after preceding writes. The control loop handles the daemon's reply.
func writeAttachmentInput(ctx context.Context, terminal io.Writer, queue *clientInputQueue, handled <-chan struct{}, emit func(clientEvent)) {
	var offset uint64
	for {
		select {
		case <-ctx.Done():
			return
		case batch := <-queue.batches:
			for _, key := range batch.keys {
				if batch.generation%2 != 0 || batch.generation != queue.generation.Load() {
					break
				}
				if key.Action != term.KeyNone {
					emit(clientEvent{keyAction: key.Action})
					select {
					case <-handled:
					case <-ctx.Done():
						return
					}
					continue
				}
				if err := writeFull(terminal, key.Data); err != nil {
					emit(clientEvent{err: err, inputFailure: true})
					return
				}
				offset += uint64(len(key.Data))
			}
			if batch.written != nil {
				batch.written <- offset
			}
		}
	}
}

// attachmentDisplay owns the local view. Only the original remote output is
// observed for mode restoration, including when buffered console output returns.
type attachmentDisplay struct {
	out   io.Writer
	modes term.InputState
	echo  *term.LinePrediction
}

func newAttachmentDisplay(out io.Writer, cols int, predict bool) *attachmentDisplay {
	d := &attachmentDisplay{out: out}
	if predict {
		// The Connected notice ends in CRLF on stderr before the event loop starts.
		stdout, outErr := os.Stdout.Stat()
		stderr, errErr := os.Stderr.Stat()
		d.echo = term.NewLinePrediction(cols, outErr == nil && errErr == nil && os.SameFile(stdout, stderr))
	}
	return d
}

func (d *attachmentDisplay) output(data []byte) error {
	rendered := data
	if d.echo != nil {
		rendered = d.echo.Output(data, time.Now())
	}
	if err := writeFull(d.out, rendered); err != nil {
		return err
	}
	d.modes.Observe(data)
	return nil
}

func (d *attachmentDisplay) input(keys []term.KeyEvent, paste bool) error {
	if d.echo == nil {
		return nil
	}
	if paste || len(keys) != 1 || keys[0].Action != term.KeyNone {
		return d.reset()
	}
	return writeFull(d.out, d.echo.Input(keys[0].Data, time.Now()))
}

func (d *attachmentDisplay) reset() error { return writeFull(d.out, d.echo.Reset()) }

func (d *attachmentDisplay) tick(now time.Time) error {
	return writeFull(d.out, d.echo.Tick(now))
}

func (d *attachmentDisplay) resize(cols int) error {
	return writeFull(d.out, d.echo.Resize(cols))
}
