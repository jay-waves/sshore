// Package pty drives the native ssho-pty worker through inherited pipes.
package pty

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"sync"

	"github.com/jay-waves/sshore/internal/taskid"
)

type TaskID = taskid.TaskID

type Size struct{ Cols, Rows int }

type ProcessInfo struct {
	PID                          int
	Shell, Directory, Foreground string
}

type worker struct {
	mu   sync.Mutex
	in   io.WriteCloser
	eof  bool
	done chan struct{}
	code int
	err  error
}

var errUnknown = errors.New("unknown PTY task")

// Launch binds the worker's raw output to the daemon, independent of UI detach.
type Launch struct {
	NoLogin, NoProfile bool
	// Managed worker settings. Environment applies to the local launcher.
	Environment                       []string
	Directory, Home, HostedExecutable string
	Cols, Rows                        int
	Command                           []string
	Worker, Term, KeyDir              string
	Started                           func(ProcessInfo)
	Args                              []string
	Secret                            []byte // Only plain SSH launches read a secret from stdin.
	Output                            io.Writer
	Stderr                            io.Writer
}

// StartPlain runs an ordinary SSH channel with no daemon registration.
func StartPlain(ctx context.Context, launch Launch) (*worker, error) {
	if launch.Secret == nil {
		launch.Secret = []byte{}
	}
	return launch.start(ctx)
}

func (launch Launch) start(ctx context.Context) (*worker, error) {
	args := []string{"--framed-output"}
	if launch.Term != "" {
		args = append(args, "--term", launch.Term)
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
	w := &worker{in: in, done: make(chan struct{})}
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

func (w *worker) Resize(cols, rows int) error {
	if cols < 1 || rows < 1 || cols > 32767 || rows > 32767 {
		return errors.New("invalid PTY size")
	}
	var size [4]byte
	binary.BigEndian.PutUint16(size[:], uint16(cols))
	binary.BigEndian.PutUint16(size[2:], uint16(rows))
	return w.send('R', size[:])
}

func (w *worker) Wait() (int, error) {
	if w == nil {
		return -1, errUnknown
	}
	<-w.done
	return w.code, w.err
}

// receive drains stdout independently of the lifetime of a UI attachment.
// A negative code denotes failure of the worker protocol itself.
func (w *worker) receive(r io.Reader, out io.Writer) (int, error) {
	var header [3]byte
	var buf [65535]byte
	ready := false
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
		switch header[0] {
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
