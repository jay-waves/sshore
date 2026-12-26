package main

import (
	"errors"
	"io"
	"os"

	"github.com/jay-waves/sshore/internal/sys"
)

type launch struct {
	Config
	term, id, home, hosted       string
	args                         []string
	metadata, noLogin, noProfile bool
}

// Each adapter translates its startup handshake and control messages. Input
// EOF ends only the write side of the PTY. Control EOF cancels the session.
type channel interface {
	io.ReadWriter
	started(error) error
	receive() (request, error)
	report(processInfo) error
	interrupt()
	exit(exitStatus)
}

type request struct {
	size    Size
	signal  string
	inspect bool
	reply   func(bool)
}
type processInfo struct {
	pid                          int
	shell, directory, foreground string
}
type exitStatus struct {
	code   int
	signal string
	err    error
}

func terminalSize(cols, rows int) Size {
	if cols < 1 || rows < 1 || cols > 32767 || rows > 32767 {
		return Size{}
	}
	return Size{uint16(cols), uint16(rows)}
}

func statusOf(err error) exitStatus {
	if err == nil {
		return exitStatus{}
	}
	if signal, n := sys.ExitSignal(err); n != 0 {
		return exitStatus{code: 255, signal: signal, err: err}
	}
	var exit interface{ ExitCode() int }
	if errors.As(err, &exit) {
		return exitStatus{code: exit.ExitCode()}
	}
	return exitStatus{code: 255, err: err}
}

func (l launch) run(ch channel, command string) {
	if l.Size.Cols == 0 {
		ch.started(os.ErrInvalid)
		return
	}
	if err := l.prepare(command); err != nil {
		ch.started(err)
		return
	}
	t, err := Start(l.Config)
	if err != nil {
		ch.started(err)
		return
	}
	defer t.Close()
	if ch.started(nil) != nil {
		return
	}
	report := func() error {
		dir, fg := t.Inspect()
		return ch.report(processInfo{t.PID(), t.Name(), dir, fg})
	}
	if l.metadata && report() != nil {
		return
	}

	done := t.pump(ch)
	requests := make(chan request)
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		defer close(requests)
		for {
			q, err := ch.receive()
			if err != nil {
				return
			}
			select {
			case requests <- q:
			case <-stopped:
				return
			}
		}
	}()
	for {
		select {
		case err := <-done:
			ch.exit(statusOf(err))
			return
		case q, ok := <-requests:
			if !ok {
				ch.interrupt()
				t.Close()
				<-done
				ch.exit(exitStatus{code: 1})
				return
			}
			var err error
			switch {
			case q.inspect:
				err = report()
			case q.signal != "":
				err = t.Signal(q.signal)
			default:
				err = t.Resize(q.size)
			}
			if q.reply != nil {
				q.reply(err == nil)
			}
			if q.inspect && err != nil {
				return
			}
		}
	}
}

func (t *Terminal) pump(ch io.ReadWriter) <-chan error {
	go func() {
		if _, err := io.Copy(t, ch); err == nil {
			t.CloseWrite()
		}
	}()
	// A slow reader must not block input, signals or child reaping.
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(ch, t)
		if err != nil {
			t.Close()
			done <- err
			return
		}
		done <- t.Wait()
	}()
	return done
}
