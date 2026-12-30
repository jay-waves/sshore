package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sshfront"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/termui"
)

// The SSH exec command is constant. Paths travel on stdin, never through a shell.
const endpointCommand = "ssho-next endpoint"

func reportEndpoint(input io.Reader, output io.Writer) error {
	name, err := io.ReadAll(io.LimitReader(input, 4097))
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
		_, err = output.Write(data)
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
	_, err = io.Copy(output, io.LimitReader(f, 256))
	return err
}

func localVisit() error { return (destination{Host: "local", Op: "shell"}).open(true) }

func remote(host, path string, args []string, request frame) error {
	d := destination{StartDir: request.Directory, NoEscape: request.noEscape, Host: host, Path: path, Args: args, Op: request.Op, ID: request.ID, NoLogin: request.NoLogin, NoProfile: request.NoProfile}
	if raw := os.Getenv("SSHO_ID"); raw != "" && !request.redirected && len(request.Command) == 0 {
		id, err := parseID(raw)
		if err != nil {
			return err
		}
		d.Directory, err = os.Getwd()
		if err != nil {
			return err
		}
		return local(frame{Op: "visit", Source: id, Visit: &d}, "")
	}
	return d.launch(request)
}

func (d destination) open(nested bool) error {
	return d.launch(frame{Op: d.Op, returnOnIdle: nested, noEscape: d.NoEscape, TaskRef: TaskRef{ID: d.ID}, LaunchContext: LaunchContext{Directory: d.StartDir, NoLogin: d.NoLogin, NoProfile: d.NoProfile}})
}
func (d destination) launch(request frame) error {
	cwd := d.Directory
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return err
		}
	}
	if d.Host == "local" {
		if d.Path != "" || len(d.Args) > 0 {
			return usage("local does not accept SSH options")
		}
		request.Remote = false
		dirPath, err := sys.ResolveStartupDirectory(cwd, request.Directory)
		if err != nil {
			return err
		}
		request.Directory = dirPath
		request.Env = os.Environ()
		dir, err := stateDir()
		if err != nil {
			return err
		}
		file, err := localEndpoint(dir, d.ID == 0)
		if err != nil {
			return err
		}
		return connect(file, (&net.Dialer{}).DialContext, &request)
	}
	request.Remote = true
	request.FrontendID = rand.Text()
	opts := connectionOptions(d.Host, d.Args, cwd)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	var original []byte

	delay := time.Second
	for {
		err := login(ctx, opts, d.Path, &original, &request)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if request.Op == "ready" {
			delay = time.Second
		}
		resumable := !request.redirected && request.ID != 0 && (request.Op == "ready" || request.Op == "resume")
		if !resumable || err == nil || !ssh.IsConnectionLoss(err) && !errors.Is(err, errBusy) {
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

func connectionOptions(host string, args []string, cwd string) ssh.Options {
	return ssh.Options{Host: host, Args: args, Directory: cwd, Environment: os.Environ(), Confirm: sshfront.Confirm, Secret: sshfront.Secret,
		Diagnostic: func(_ context.Context, message string) { fmt.Fprintln(os.Stderr, termui.CleanText(message)) }}
}

func login(ctx context.Context, opts ssh.Options, path string, original *[]byte, request *frame) error {
	client, err := sshfront.Dial(ctx, opts, "ssho-next", os.Stderr)
	if err != nil {
		return err
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	timeout := time.AfterFunc(10*time.Second, func() { client.Close() })
	defer timeout.Stop()
	p, err := client.Start(endpointCommand, os.Stderr)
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
		// Only a missing executable on initial shell setup permits plain SSH.
		var exit interface{ ExitStatus() int }
		if request.Op == "shell" && request.Directory == "" && !request.NoLogin && !request.NoProfile && len(file) == 0 && errors.As(err, &exit) && exit.ExitStatus() == 127 {
			timeout.Stop()
			session, openErr := client.NewSession()
			if openErr != nil {
				return openErr
			}
			return status(sshfront.Plain(ctx, session, opts.Host, request.Command, request.redirected))
		}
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
