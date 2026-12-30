package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/jay-waves/sshore/internal/sys"
)

type workerLaunch struct {
	directory string
	env       []string
	log       io.Writer
	prompt    func(context.Context, string) ([]byte, error)
}

// Mount workers keep stdin for control. Tunnels consume only the credential line.
func (l workerLaunch) start(ctx context.Context, name string, args []string, credentials io.Reader, control bool) (*exec.Cmd, io.WriteCloser, io.ReadCloser, error) {
	path, err := nativeWorkerPath(name)
	if err != nil {
		return nil, nil, nil, err
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir, cmd.Env, cmd.Stderr = l.directory, l.env, l.log
	if control {
		sys.DetachWorker(cmd)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, nil, fmt.Errorf("start %s: %w", path, err)
	}
	if credentials != nil {
		if _, err := io.Copy(in, credentials); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return nil, nil, nil, err
		}
	}
	if !control {
		in.Close()
	}
	return cmd, in, out, nil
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
