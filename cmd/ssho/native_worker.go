package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

type workerLaunch struct {
	directory string
	env       []string
	log       io.Writer
	prompt    func(context.Context, string) ([]byte, error)
}

// The launcher owns startup failures. Once ready, a single goroutine drains
// stdout and reaps the child, even while the daemon awaits the CLI's commit.
type runningWorker struct {
	stop resourceStop
	done chan struct{}
	err  error
}

func watchWorker(cmd *exec.Cmd, stdout io.Reader, cancel context.CancelFunc, stop resourceStop) *runningWorker {
	return reapWorker(cmd, cancel, stop, func() { _, _ = io.Copy(io.Discard, stdout) })
}

func reapWorker(cmd *exec.Cmd, cancel context.CancelFunc, stop resourceStop, drain func()) *runningWorker {
	w := &runningWorker{stop: stop, done: make(chan struct{})}
	go func() {
		drain()
		w.err = cmd.Wait()
		cancel()
		close(w.done)
	}()
	return w
}

func (w *runningWorker) wait() error {
	<-w.done
	return w.err
}

func (w *runningWorker) startupError() error {
	if w.err != nil {
		return w.err
	}
	return errors.New("worker exited before resource commit")
}

func nativeWorkerPath(name string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	worker := filepath.Join(filepath.Dir(exe), name)
	if runtime.GOOS == "windows" {
		worker += ".exe"
	} else if filepath.Dir(exe) == "/usr/bin" {
		worker = filepath.Join("/usr/lib/ssho", name)
	}
	return worker, nil
}
