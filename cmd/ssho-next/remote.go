package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
)

// The SSH exec command is constant. Paths travel on stdin, never through a shell.
func reportEndpoint() error {
	name, err := io.ReadAll(io.LimitReader(os.Stdin, 4097))
	if err != nil {
		return err
	}
	if len(name) == 0 || string(name) == "resume" {
		dir, err := stateDir()
		if err != nil {
			return err
		}
		data, err := localEndpoint(dir, len(name) == 0)
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(data)
		return err
	}
	path := string(name)
	if len(name) > 4096 || !filepath.IsAbs(path) || filepath.Base(path) != "endpoint" {
		return fmt.Errorf("expected absolute endpoint path")
	}
	if err = sys.CheckPrivateStatePath(filepath.Dir(path), true); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(os.Stdout, io.LimitReader(f, 256))
	return err
}

var errLocalShell = errors.New("open local shell")

// The SSH frontend owns this return address. The local daemon only owns
// the new shell, even when the caller itself is inside another ssho PTY.
func localVisit() error {
	dir, err := stateDir()
	if err != nil {
		return err
	}
	file, err := localEndpoint(dir, true)
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	f := frame{Op: "shell", returnOnIdle: true, LaunchContext: LaunchContext{Directory: cwd, Env: os.Environ()}}
	return connect(file, (&net.Dialer{}).DialContext, &f)
}

func remote(host, path string, args []string, request frame) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	opts := ssh.Options{Host: host, Args: args, Directory: cwd, Environment: os.Environ(), RequireKnownHost: true}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	opts.Diagnostic = func(_ context.Context, message string) { fmt.Fprintln(os.Stderr, message) }
	request.Remote = true
	request.returnOnIdle = os.Getenv("SSHO_ID") != ""
	var original []byte

	visiting := false
	delay := time.Second
	for {
		err := login(ctx, opts, path, &original, &request)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errLocalShell) {
			if err := localVisit(); err != nil {
				fmt.Fprintln(os.Stderr, err)
			}
			visiting = true
			request.Op = "resume"
			continue
		}
		if request.Op == "ready" {
			visiting = false
			delay = time.Second
		}
		if visiting && errors.Is(err, errBusy) {
			return err
		}
		if request.ID == 0 || err == nil || !ssh.IsConnectionLoss(err) && !errors.Is(err, errBusy) {
			return err
		}
		request.Op = "resume"
		fmt.Print("\x1b]0;ssho: reconnecting\a")
		fmt.Fprintf(os.Stderr, "Reconnecting to shell/%08x in %s (Ctrl+C to cancel)\n", request.ID, delay)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = min(2*delay, 16*time.Second)
	}
}

func login(ctx context.Context, opts ssh.Options, path string, original *[]byte, request *frame) error {
	client, err := ssh.Dial(ctx, opts)
	if err != nil {
		return err
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	timeout := time.AfterFunc(10*time.Second, func() { client.Close() })
	defer timeout.Stop()
	p, err := client.Start("ssho-next endpoint", os.Stderr)
	if err != nil {
		return err
	}
	defer p.Close()
	if path == "" && request.Op == "resume" {
		path = "resume"
	}
	if _, err = io.WriteString(p, path); err != nil {
		return err
	}
	if err = p.CloseWrite(); err != nil {
		return err
	}
	file, err := io.ReadAll(io.LimitReader(p, 257))
	if err != nil {
		return err
	}
	if len(file) > 256 {
		return fmt.Errorf("invalid remote endpoint")
	}
	if err = p.Wait(); err != nil {
		return err
	}
	timeout.Reset(peerTimeout)
	if *original == nil {
		*original = file
	} else if !bytes.Equal(file, *original) {
		return errors.New("remote daemon changed")
	}
	return connect(file, func(ctx context.Context, _ string, address string) (net.Conn, error) {
		c, err := client.DialTCP(ctx, address)
		if err != nil {
			return nil, err
		}
		return &watchedConn{c, timeout}, nil
	}, request)
}

// SSH channels do not implement socket deadlines. Closing the SSH transport
// also interrupts a stalled channel write when peer heartbeats stop.
type watchedConn struct {
	net.Conn
	timer *time.Timer
}

func (c *watchedConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.timer.Reset(peerTimeout)
	}
	return n, err
}
