package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/gob"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sshfront"
	"github.com/jay-waves/sshore/internal/sys"
)

func localVisit() error { return (destination{Host: "local", Op: "shell"}).open(true) }

func remote(route accountRoute, request frame) error {
	d := destination{StartDir: request.Directory, NoEscape: request.noEscape, Host: cmp.Or(route.wslDistribution, route.host), Directory: route.sshDirectory, Expected: route.mountDestination, Args: route.ssh, Op: request.Op, ID: request.ID, NoLogin: request.NoLogin, NoProfile: request.NoProfile}
	if raw := os.Getenv("SSHO_ID"); raw != "" && !request.redirected && len(request.Command) == 0 {
		id, err := parseID(raw)
		if err != nil {
			return err
		}
		d.Directory, err = os.Getwd()
		if err != nil {
			return err
		}
		return local(frame{Op: "visit", Source: id, Visit: &d})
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
		if len(d.Args) > 0 {
			return usage("local does not accept SSH options")
		}
		request.Remote = false
		dirPath, err := sys.ResolveStartupDirectory(cwd, request.Directory)
		if err != nil {
			return err
		}
		request.Directory = dirPath
		request.Env = os.Environ()
		return localConnect(request)
	}
	request.Remote = true
	request.route = &Connection{Host: d.Host, SSH: ssh.RouteArgs(d.Args), Directory: cwd}
	request.FrontendID = rand.Text()
	opts := sshConnectionOptions(accountRoute{host: d.Host, ssh: d.Args, sshDirectory: cwd, mountDestination: d.Expected})
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	var original string

	delay := time.Second
	for {
		err := login(ctx, opts, &original, &request)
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

func login(ctx context.Context, opts ssh.Options, original *string, request *frame) error {
	client, err := dialAccount(ctx, opts, os.Stderr)
	if err != nil {
		return err
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	timeout := time.AfterFunc(10*time.Second, func() { client.Close() })
	defer timeout.Stop()
	operation := "workspace"
	if request.Op == "resume" {
		operation = "resolve"
	}
	record, err := remoteDaemonEndpoint(ctx, client, operation)
	if err != nil {
		if errors.Is(err, errDialUnavailable) && request.Op == "shell" && request.Directory == "" && !request.NoLogin && !request.NoProfile {
			timeout.Stop()
			session, err := client.NewSession()
			// The server may close the transport after the failed probe.
			// Retry only channel creation, before any command can run.
			if ssh.IsConnectionLoss(err) && ctx.Err() == nil {
				client.Close()
				fresh, dialErr := dialAccount(ctx, opts, os.Stderr)
				if dialErr != nil {
					return dialErr
				}
				defer fresh.Close()
				stopFresh := context.AfterFunc(ctx, func() { fresh.Close() })
				defer stopFresh()
				session, err = fresh.NewSession()
			}
			if err != nil {
				return err
			}
			return status(sshfront.Plain(ctx, session, opts.Host, request.Command, request.redirected))
		}
		return err
	}
	if !validDaemonAddress(record.DataAddress) || *original != "" && *original != record.UID {
		return errors.New("remote daemon changed")
	}
	*original = record.UID
	stream, err := client.DialTCP(ctx, record.DataAddress)
	if err != nil {
		return err
	}
	defer stream.Close()
	if _, err = openDaemonData(ctx, stream, record.DaemonEndpoint, dataWorkspace, nil); err != nil {
		return err
	}
	timeout.Reset(peerTimeout)
	return attach(&watchedConn{stream, timeout}, request)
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

func local(f frame) error {
	var err error
	if id := os.Getenv("SSHO_ID"); id != "" && !f.redirected && len(f.Command) == 0 {
		switch f.Op {
		case "shell", "screen":
			f.Persistent = f.Op == "screen"
			f.Op = "child"
		case "attach":
			if f.ID != 0 {
				f.Op = "switch"
			}
		}
		if f.Op == "child" || f.Op == "switch" {
			f.Source, err = parseID(id)
			if err != nil {
				return err
			}
		}
	}
	return localConnect(f)
}

func localConnect(f frame) error {
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	var record Daemon
	var err error
	switch f.Op {
	case "shell", "screen", "attach", "child":
		cwd, e := os.Getwd()
		if e != nil {
			return e
		}
		f.Directory, err = sys.ResolveStartupDirectory(cwd, f.Directory)
		if err != nil {
			return err
		}
		f.Env = os.Environ()
		record, err = ensureLocalDaemonContext(ctx)
	default:
		record, err = existingDaemon()
	}
	if err != nil {
		return err
	}
	deadline, _ := ctx.Deadline()
	c, err := dialDaemonStream(ctx, record.DaemonEndpoint, deadline, dataWorkspace, nil)
	if err != nil {
		return err
	}
	defer c.Close()
	switch f.Op {
	case "visit", "child", "switch", "pin":
		if err = gob.NewEncoder(c).Encode(f); err != nil {
			return err
		}
		var response frame
		if err = gob.NewDecoder(c).Decode(&response); err != nil {
			return err
		}
		if response.Op == "error" {
			return errors.New(string(response.Data))
		}
		return nil
	}
	c.SetDeadline(time.Time{})
	return attach(c, &f)
}
func parseID(raw string) (uint32, error) {
	id, err := strconv.ParseUint(strings.TrimPrefix(raw, "shell/"), 16, 32)
	if err != nil || id == 0 {
		return 0, usage("invalid shell ID %q", raw)
	}
	return uint32(id), nil
}

type exitCode int

func (code exitCode) Error() string   { return fmt.Sprintf("exit status %d", code) }
func (code exitCode) ExitStatus() int { return int(code) }

func status(code int, err error) error {
	if err != nil || code == 0 {
		return err
	}
	return exitCode(code)
}
