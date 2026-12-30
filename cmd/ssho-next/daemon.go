package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/account"
	logutil "github.com/jay-waves/sshore/internal/log"
	"github.com/jay-waves/sshore/internal/pty"
	"github.com/jay-waves/sshore/internal/sys"
)

// The owner lock, not a potentially stale endpoint, determines liveness.
func localEndpoint(dir string, create bool) ([]byte, error) {
	if !create {
		if _, err := os.Stat(dir); err != nil {
			return nil, err
		}
	}
	if _, err := account.PrepareDir(dir, ""); err != nil {
		return nil, err
	}
	start, err := account.Lock(filepath.Join(dir, "startup.lock"))
	if err != nil {
		return nil, err
	}
	defer start.Close()
	owner, err := account.OpenLock(filepath.Join(dir, "lock"))
	if err != nil {
		return nil, err
	}
	err = owner.TryLock()
	owner.Close()
	file := filepath.Join(dir, "endpoint")
	if errors.Is(err, sys.ErrFileLockBusy) {
		return os.ReadFile(file)
	}
	if err != nil {
		return nil, err
	}
	if !create {
		return nil, os.ErrNotExist
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, "daemon-child")
	sys.DetachAccountDaemon(cmd)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	defer out.Close()
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	timer := time.AfterFunc(10*time.Second, func() { out.Close() })
	defer timer.Stop()
	data, err := io.ReadAll(io.LimitReader(out, 4096))
	if err != nil || strings.TrimSpace(string(data)) != "ready" {
		cmd.Process.Kill()
		cmd.Wait()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("daemon startup failed: %s", strings.TrimSpace(string(data)))
	}
	go cmd.Wait()
	return os.ReadFile(file)
}

func daemon(child bool) error {
	dir, err := stateDir()
	if err != nil {
		return err
	}
	if _, err = account.PrepareDir(dir, ""); err != nil {
		return err
	}
	lock, err := account.OpenLock(filepath.Join(dir, "lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = lock.TryLock(); err != nil {
		return err
	}
	defer sys.ProtectDaemonHangups()()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	path := filepath.Join(filepath.Dir(exe), "ssho-pty")
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	worker, err := pty.Dial(path, nil, os.Stderr)
	if err != nil {
		return err
	}
	defer worker.Close()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer l.Close()
	machine, err := account.MachineID(filepath.Join(filepath.Dir(dir), "state"), false)
	if err != nil {
		return err
	}
	key := rand.Text()
	file := filepath.Join(dir, "endpoint")
	if err = account.WriteFile(file, []byte(l.Addr().String()+"\n"+key)); err != nil {
		return err
	}
	defer os.Remove(file)
	logutil.New(os.Stderr).Info("Daemon running.")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	context.AfterFunc(ctx, func() { l.Close() })
	if child {
		fmt.Println("ready")
		os.Stdout.Close()
	} else {
		fmt.Printf("%q attach %q\n", filepath.ToSlash(exe), filepath.ToSlash(file))
	}
	return serve(l, key, machine, worker)
}
