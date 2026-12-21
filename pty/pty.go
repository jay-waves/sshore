// Package pty drives the native ssho-pty worker through inherited pipes.
package pty

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/taskid"
)

type TaskID = taskid.TaskID

type Size struct{ Cols, Rows int }

type ProcessInfo struct {
	PID                          int
	Shell, Directory, Foreground string
}

// Manager is scoped to one daemon. Its zero value is ready to use.
type Manager struct {
	mu    sync.Mutex
	tasks map[TaskID]*worker
}

type worker struct {
	mu      sync.Mutex
	in      io.WriteCloser
	process *os.Process
	ready   chan ProcessInfo
	abort   chan struct{}
	infoMu  sync.Mutex
	pending chan ProcessInfo
	eof     bool
	done    chan struct{}
	code    int
	err     error
}

var errUnknown = errors.New("unknown PTY task")

// Launch binds the worker's raw output to the daemon, independent of UI detach.
type Launch struct {
	// Managed worker settings. Environment applies to the local launcher.
	Environment                       []string
	Directory, Home, HostedExecutable string
	Cols, Rows                        int
	Command                           []string
	Worker, Term                      string
	Started                           func(ProcessInfo)
	Args                              []string
	Secret                            []byte // nil for local workers, empty slice for an unencrypted SSH key
	Output                            io.Writer
	Stderr                            io.Writer
}

// Start waits for SSH channel readiness. Wait reports its eventual exit.
// Closing the returned input sends EOF and leaves controls usable.
func (m *Manager) Start(id TaskID, launch Launch) (io.WriteCloser, error) {
	if launch.Secret != nil {
		return nil, errors.New("managed PTY requires a worker endpoint")
	}
	if id.Kind() != taskid.TaskShell {
		return nil, errors.New("expected shell task ID")
	}
	m.mu.Lock()
	if m.tasks[id] != nil {
		m.mu.Unlock()
		return nil, errors.New("PTY task already started")
	}
	w, err := launch.start(context.Background(), id)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if m.tasks == nil {
		m.tasks = make(map[TaskID]*worker)
	}
	m.tasks[id] = w
	m.mu.Unlock()
	timer := time.NewTimer(25 * time.Second)
	defer timer.Stop()
	select {
	case info := <-w.ready:
		if launch.Started != nil {
			launch.Started(info)
		}
		return w, nil
	case <-w.done:
		_ = m.Close(id)
		return nil, w.err
	case <-timer.C:
		close(w.abort)
		_ = w.process.Kill()
		_ = m.Close(id)
		return nil, errors.New("PTY startup timed out")
	}
}

// StartPlain runs an ordinary SSH channel with no daemon registration.
func StartPlain(ctx context.Context, launch Launch) (*worker, error) {
	if launch.Secret == nil {
		launch.Secret = []byte{}
	}
	return launch.start(ctx, 0)
}

func (launch Launch) start(ctx context.Context, id TaskID) (*worker, error) {
	args := []string{"--framed-output"}
	if launch.Term != "" {
		args = append(args, "--term", launch.Term)
	}
	if launch.Secret == nil {
		args = append(args, "--task-id", id.String())
		if launch.Directory != "" {
			args = append(args, "--directory", launch.Directory)
		}
		if launch.Home != "" {
			args = append(args, "--home", launch.Home)
		}
		if launch.HostedExecutable != "" {
			args = append(args, "--hosted-executable", launch.HostedExecutable)
		}
	}
	if launch.Cols != 0 || launch.Rows != 0 {
		args = append(args, "--cols", strconv.Itoa(launch.Cols), "--rows", strconv.Itoa(launch.Rows))
	}
	args = append(args, launch.Args...)
	if len(launch.Command) != 0 {
		args = append(args, "--")
		args = append(args, launch.Command...)
	}
	cmd := exec.CommandContext(ctx, launch.Worker, args...)
	cmd.Env = launch.Environment
	cmd.Stderr = launch.Stderr
	var diagnostics workerDiagnostics
	if id != 0 && cmd.Stderr == nil {
		cmd.Stderr = &diagnostics
		// A descendant can inherit stderr after the client has exited.
		cmd.WaitDelay = 2 * time.Second
	}
	if bytes.IndexAny(launch.Secret, "\r\n\x00") >= 0 {
		return nil, errors.New("invalid SSH secret line")
	}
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
		in.Close()
		out.Close()
		return nil, err
	}
	w := &worker{in: in, process: cmd.Process, done: make(chan struct{})}
	if id != 0 {
		w.ready = make(chan ProcessInfo)
		w.abort = make(chan struct{})
	}
	go func() {
		defer close(w.done)
		code, result := w.receive(out, launch.Output)
		out.Close()
		if code < 0 {
			_ = cmd.Process.Kill()
		}
		waitErr := cmd.Wait()
		if code < 0 || waitErr != nil {
			w.code, w.err = 1, errors.Join(result, waitErr)
			if detail := strings.TrimSpace(diagnostics.String()); detail != "" {
				w.err = fmt.Errorf("%s: %w", detail, w.err)
			}
			return
		}
		w.code, w.err = code, result
	}()
	if launch.Secret != nil {
		line := append(bytes.Clone(launch.Secret), '\n')
		_, err := in.Write(line)
		clear(line)
		if err != nil {
			in.Close()
			_ = cmd.Process.Kill()
			<-w.done
			return nil, err
		}
	}
	return w, nil
}

func (m *Manager) lookup(id TaskID) *worker {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tasks[id]
}

// Drain all diagnostics while keeping only a bounded startup error.
type workerDiagnostics struct{ text strings.Builder }

func (d *workerDiagnostics) String() string { return d.text.String() }
func (d *workerDiagnostics) Write(data []byte) (int, error) {
	d.text.Write(data[:min(len(data), 4096-d.text.Len())])
	return len(data), nil
}

// One writer at a time keeps data and control frames intact.
func (w *worker) send(tag byte, data []byte) error {
	if w == nil {
		return errUnknown
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.eof {
		switch tag {
		case 'D':
			return io.ErrClosedPipe
		case 'E':
			return nil
		}
	}
	frame := make([]byte, 3+len(data))
	frame[0] = tag
	binary.BigEndian.PutUint16(frame[1:], uint16(len(data)))
	copy(frame[3:], data)
	// A blocked pipe cannot be interrupted with SetWriteDeadline on Windows.
	// A partial frame makes the connection unusable, so retire the worker.
	if w.ready != nil {
		timer := time.AfterFunc(5*time.Second, func() { _ = w.process.Kill() })
		defer timer.Stop()
	}
	_, err := w.in.Write(frame)
	if err == nil && tag == 'E' {
		w.eof = true
	}
	return err
}

func (w *worker) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		size := min(len(p), 65535)
		if err := w.send('D', p[:size]); err != nil {
			return n, err
		}
		n += size
		p = p[size:]
	}
	return n, nil
}

func (w *worker) Close() error { return w.send('E', nil) }

func (m *Manager) Resize(id TaskID, cols, rows int) error {
	return m.lookup(id).Resize(cols, rows)
}

func (w *worker) Resize(cols, rows int) error {
	if cols < 1 || rows < 1 || cols > 32767 || rows > 32767 {
		return errors.New("invalid PTY size")
	}
	var size [4]byte
	binary.BigEndian.PutUint16(size[:], uint16(cols))
	binary.BigEndian.PutUint16(size[2:], uint16(rows))
	return w.send('R', size[:])
}

// Redraw refreshes the newly attached display without changing its final size.
func (m *Manager) Redraw(id TaskID) error { return m.Signal(id, "WINCH") }

func (m *Manager) Signal(id TaskID, name string) error {
	if len(name) == 0 || len(name) > 64 {
		return errors.New("invalid SSH signal")
	}
	for _, c := range name {
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return errors.New("invalid SSH signal")
		}
	}
	return m.lookup(id).send('S', []byte(name))
}

// Wait includes output delivery. A nonzero worker exit code is a result.
func (m *Manager) Wait(id TaskID) (int, error) {
	return m.lookup(id).Wait()
}

func (w *worker) Wait() (int, error) {
	if w == nil {
		return -1, errUnknown
	}
	<-w.done
	return w.code, w.err
}

// Cancel leaves the result available until the session releases its ID.
func (m *Manager) Cancel(id TaskID) error {
	w := m.lookup(id)
	if w == nil {
		return nil
	}
	return w.cancel()
}

func (w *worker) cancel() error {
	select {
	case <-w.done:
		return nil
	default:
	}
	timer := time.AfterFunc(8*time.Second, func() { _ = w.process.Kill() })
	defer timer.Stop()
	err := w.send('X', nil)
	<-w.done
	if err != nil {
		return w.err
	}
	return nil
}

func (m *Manager) Close(id TaskID) error {
	w := m.lookup(id)
	if w == nil {
		return nil
	}
	_ = w.cancel()
	m.mu.Lock()
	if m.tasks[id] == w {
		delete(m.tasks, id)
	}
	m.mu.Unlock()
	return w.err
}

// receive drains stdout independently of the lifetime of a UI attachment.
// A negative code denotes failure of the worker protocol itself.
func (w *worker) receive(r io.Reader, out io.Writer) (int, error) {
	var header [3]byte
	var buf [65535]byte
	ready := false
	started := w.ready == nil
	for {
		if _, err := io.ReadFull(r, header[:]); err != nil {
			return -1, fmt.Errorf("PTY worker output: %w", err)
		}
		data := buf[:binary.BigEndian.Uint16(header[1:])]
		if _, err := io.ReadFull(r, data); err != nil {
			return -1, err
		}
		if !ready {
			if header[0] != 'R' || len(data) != 0 {
				return -1, errors.New("expected PTY ready frame")
			}
			ready = true
			continue
		}
		if !started && header[0] != 'I' {
			return -1, errors.New("expected initial PTY process information")
		}
		switch header[0] {
		case 'I':
			fields := strings.Split(string(data), "\x00")
			if len(fields) != 4 || w.ready == nil {
				return -1, errors.New("invalid PTY process information")
			}
			pid, err := strconv.Atoi(fields[0])
			if err != nil || pid <= 0 {
				return -1, errors.New("invalid shell PID")
			}
			info := ProcessInfo{pid, fields[1], fields[2], fields[3]}
			if !started {
				select {
				case w.ready <- info:
					started = true
				case <-w.abort:
					return -1, context.Canceled
				}
			} else {
				w.infoMu.Lock()
				if w.pending != nil {
					w.pending <- info
					close(w.pending)
					w.pending = nil
				}
				w.infoMu.Unlock()
			}
			continue
		case 'D':
			if out != nil {
				n, err := out.Write(data)
				if err != nil {
					return -1, err
				}
				if n != len(data) {
					return -1, io.ErrShortWrite
				}
			}
			continue
		case 'C':
			code, err := strconv.ParseUint(string(data), 10, 32)
			if err == nil {
				return int(code), nil
			}
		case 'S':
			if len(data) > 0 {
				return 255, fmt.Errorf("shell terminated by signal %q", data)
			}
		case 'M':
			if len(data) == 0 {
				return 255, errors.New("missing SSH exit status")
			}
		case 'X':
			if len(data) == 0 {
				return 0, nil
			}
		}
		return -1, errors.New("invalid PTY output frame")
	}
}

// Inspect requests a live snapshot from the process owner. Inventory queries
// must not wait behind terminal backpressure or hold session locks.
func (m *Manager) Inspect(id TaskID) ProcessInfo {
	w := m.lookup(id)
	if w == nil {
		return ProcessInfo{}
	}
	w.infoMu.Lock()
	if w.pending != nil {
		w.infoMu.Unlock()
		return ProcessInfo{}
	}
	reply := make(chan ProcessInfo, 1)
	w.pending = reply
	w.infoMu.Unlock()
	go func() { _ = w.send('I', nil) }()
	select {
	case info := <-reply:
		return info
	case <-w.done:
	case <-time.After(250 * time.Millisecond):
	}
	return ProcessInfo{}
}
