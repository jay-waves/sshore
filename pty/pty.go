// Package pty drives the native ssho-pty worker through inherited pipes.
package pty

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os/exec"
	"sync"

	"github.com/jay-waves/sshore/internal/taskid"
)

type TaskID = taskid.TaskID

// Manager is scoped to one daemon. Its zero value is ready to use.
type Manager struct {
	mu    sync.Mutex
	tasks map[TaskID]*worker
}

type worker struct {
	mu    sync.Mutex
	in    io.WriteCloser
	eof   bool
	done  chan struct{}
	code  int
	err   error
}

var errUnknown = errors.New("unknown PTY task")

// Launch binds the worker's raw output to the daemon, independent of UI detach.
type Launch struct {
	Worker string
	Args   []string
	Secret []byte // nil for local workers, empty slice for an unencrypted SSH key
	Output io.Writer
	Stderr io.Writer
}

// Start returns after spawning the worker. Wait reports its eventual exit.
// Closing the returned input sends EOF and leaves controls usable.
func (m *Manager) Start(id TaskID, launch Launch) (io.WriteCloser, error) {
	cmd := exec.Command(launch.Worker, launch.Args...)
	if launch.Secret == nil {
		cmd.Args = append(cmd.Args, "--task-id", id.String())
	}
	cmd.Stdout, cmd.Stderr = launch.Output, launch.Stderr
	if bytes.IndexAny(launch.Secret, "\r\n\x00") >= 0 {
		return nil, errors.New("invalid SSH secret line")
	}
	if id.Kind() != taskid.TaskShell {
		return nil, errors.New("expected shell task ID")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tasks[id] != nil {
		return nil, errors.New("PTY task already started")
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		in.Close()
		return nil, err
	}
	w := &worker{in: in, done: make(chan struct{})}
	if m.tasks == nil {
		m.tasks = make(map[TaskID]*worker)
	}
	m.tasks[id] = w
	go func() {
		w.err = cmd.Wait()
		w.code = cmd.ProcessState.ExitCode()
		if _, ok := w.err.(*exec.ExitError); ok && w.code >= 0 {
			w.err = nil
		}
		close(w.done)
	}()
	if launch.Secret != nil {
		line := append(bytes.Clone(launch.Secret), '\n')
		_, err := in.Write(line)
		clear(line)
		if err != nil {
			in.Close()
			delete(m.tasks, id)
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
	if cols < 1 || rows < 1 || cols > 32767 || rows > 32767 {
		return errors.New("invalid PTY size")
	}
	var size [4]byte
	binary.BigEndian.PutUint16(size[:], uint16(cols))
	binary.BigEndian.PutUint16(size[2:], uint16(rows))
	return m.lookup(id).send('R', size[:])
}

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
	w := m.lookup(id)
	if w == nil {
		return -1, errUnknown
	}
	<-w.done
	return w.code, w.err
}

// Close cancels a running task and releases its ID after native cleanup.
func (m *Manager) Close(id TaskID) error {
	w := m.lookup(id)
	if w == nil {
		return nil
	}
	select {
	case <-w.done:
	default:
		if err := w.send('X', nil); err != nil {
			select {
			case <-w.done:
			default:
				return err
			}
		}
		<-w.done
	}
	m.mu.Lock()
	if m.tasks[id] == w {
		delete(m.tasks, id)
	}
	m.mu.Unlock()
	return w.err
}
