package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/wsl"
)

func platformFlags(o *options) {
	flag.BoolVar(&o.vsock, "vsock", false, "Accept a WSL host connection")
	flag.BoolFunc("guard", "Reap the worker cgroup when stdin closes", func(string) error {
		o.interactive = guardWorker
		return nil
	})
	shellFlags(o)
}
func (o *options) connect() (net.Conn, error) {
	parent, stop, err := startGuard()
	if err != nil {
		return nil, err
	}
	o.stopGuard = stop
	o.defaults.TaskCgroup = parent
	if o.vsock {
		return wsl.AcceptHost()
	}
	return pipes{os.Stdin}, nil
}

// The guard stays outside the subtree it owns. Only the worker holds the
// pipe writer, so SIGKILL and normal shutdown use the same cleanup path.
func guardWorker() error {
	signal.Ignore(syscall.SIGPIPE) // The worker can die before reading the path.
	parent, err := sys.DelegatedCgroup()
	if err != nil {
		return fmt.Errorf("PTY requires a delegated cgroup v2 subtree: %w", err)
	}
	group, dir, err := sys.NewTaskCgroup(parent)
	if err != nil {
		return err
	}
	dir.Close()
	if _, err = fmt.Fprintln(os.Stdout, dir.Name()); err == nil {
		_, err = io.Copy(io.Discard, os.Stdin)
	}
	return errors.Join(err, group.Kill(), group.Remove())
}

func startGuard() (string, func() error, error) {
	cmd := exec.Command("/proc/self/exe", "--guard")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return "", nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return "", nil, err
	}
	defer out.Close()
	if err := cmd.Start(); err != nil {
		in.Close()
		return "", nil, err
	}
	stop := func() error {
		in.Close()
		return cmd.Wait()
	}
	path, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		return "", nil, errors.Join(fmt.Errorf("start PTY guard: %w", err), stop())
	}
	return path[:len(path)-1], stop, nil
}
