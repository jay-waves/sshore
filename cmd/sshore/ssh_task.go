package main

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	transportio "github.com/jay-waves/sshore/internal/ssh"
)

// The foreground client owns the SSH transport across its same-host switches.
func openRemoteShellTransport(ctx context.Context, o *options, transports clientTransports, auth *sshAuthEndpoint, observed *transportio.Destination) (net.Conn, error) {
	mode := "new"
	name := o.session
	if o.command == "attach" {
		mode = "attach"
		if o.instance != 0 {
			name = o.instance.String()
		}
	}
	req := remoteServiceRequest{Operation: "shell", Mode: mode, Name: name, Instance: o.instance, Directory: o.startupDirectory}
	var hostname string
	req.onHost = func(info hostInfo) { hostname = info.Hostname }
	connection := remoteService(sshConnectionOptions(*o), req)
	// Mount lookup applies to this launch. Later shell switches and
	// reconnections use their own session route.
	o.mountDestination = nil
	if auth != nil {
		connection.Confirm, connection.Secret = auth.callbacks()
	}
	if o.reconnecting {
		connection.RequireKnownHost = true
		connection.Confirm, connection.Secret = nil, nil
	}
	connection = withSSHDiagnostics(connection, os.Stderr, auth)
	// Cancellation covers setup. Once open, the transport lives until the client releases it.
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopSetup := context.AfterFunc(ctx, cancel)
	defer stopSetup()
	diagnostics := &shellDiagnostics{}
	pipes, err := transportio.Start(lifetime, connection, diagnostics)
	if err != nil {
		cancel()
		return nil, err
	}
	if observed != nil {
		*observed = pipes.Destination()
	}
	return attachGuestShell(ctx, o, transports, pipes, hostname, diagnostics, lifetime, cancel)
}

// guestShell is one authenticated exec plus later loopback dials.
// SSH dials through the connection. WSL dials through another service process.
type guestShell interface {
	io.ReadWriter
	DialTCP(context.Context, string) (net.Conn, error)
	CloseAndWait() error
	Destination() transportio.Destination
}

func attachGuestShell(ctx context.Context, o *options, transports clientTransports, pipes guestShell, hostname string, diagnostics *shellDiagnostics, lifetime context.Context, cancel context.CancelFunc) (net.Conn, error) {
	mode := "new"
	name := o.session
	if o.command == "attach" {
		mode = "attach"
		if o.instance != 0 {
			name = o.instance.String()
		}
	}
	closeGuest := func() { cancel(); _ = pipes.CloseAndWait() }
	ready, err := negotiateShellSetup(pipes, o.host, mode == "attach" && name == "")
	if err != nil {
		if errors.Is(err, io.EOF) {
			if process, ok := pipes.(*transportio.Process); ok {
				err = remoteSetupExit(process)
			}
		}
		closeGuest()
		return nil, err
	}
	if diagnostics != nil {
		diagnostics.mu.Lock()
		diagnostics.finished = true
		diagnostics.mu.Unlock()
	}
	setup, err := remoteShellSetup(ready)
	if err != nil {
		closeGuest()
		return nil, err
	}
	if mode == "attach" && o.instance != 0 && o.instance != setup.Target.Instance {
		closeGuest()
		return nil, fmt.Errorf("shell instance changed; refresh with ssho pslist")
	}
	info := ready.AdvertisedHost()
	info.Hostname = hostname
	destination := pipes.Destination()
	info.User, info.Address, info.Port = destination.User, destination.ObservedAddress(""), destination.Port
	if ready.Host != nil && ready.Host.SSHServer != "" {
		info.Address = destination.ObservedAddress(ready.Host.SSHServer)
	}
	o.hostInfo = info
	host := o.host
	go func() {
		var shells []shellView
		if err := json.UnmarshalRead(io.LimitReader(pipes, daemonBodyLimit), &shells); err == nil && shells != nil {
			_ = syncObservedShells(host, info, shells)
		}
	}()
	o.instance = setup.Target.Instance
	open := func(ctx context.Context, uid string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		channel, err := pipes.DialTCP(ctx, setup.Daemon.DataAddress)
		if err != nil {
			return nil, err
		}
		return openDaemonData(ctx, channel, setup.Daemon, dataTask, uid)
	}
	closeTask := closeGuest
	if mode == "new" {
		stop, done, err := claimShellOwner(lifetime, func() (net.Conn, error) { return open(ctx, setup.Target.Instance.String()) }, setup.Target.Instance.String())
		if err != nil {
			closeGuest()
			return nil, err
		}
		go func() { <-done; cancel() }()
		closeTask = func() { stop(); closeGuest() }
	}
	return transports.openTaskStream(ctx, o, clientTransport{open: open, close: closeTask, abort: cancel})
}

type shellDiagnostics struct {
	mu       sync.Mutex
	finished bool
}

func (d *shellDiagnostics) Write(data []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.finished {
		for line := range strings.SplitSeq(strings.TrimSuffix(string(data), "\n"), "\n") {
			fmt.Fprintln(os.Stderr, cleanText(strings.TrimSuffix(line, "\r")))
		}
	}
	return len(data), nil
}

func claimShellOwner(ctx context.Context, open func() (net.Conn, error), instance string) (func(), <-chan struct{}, error) {
	c, err := open()
	if err != nil {
		return nil, nil, err
	}
	handshake := time.AfterFunc(5*time.Second, func() { c.Close() })
	defer handshake.Stop()
	if err := writeMessage(c, message{Type: "shell_owner", Instance: taskNumber(instance), SoftwareVersion: version}); err != nil {
		c.Close()
		return nil, nil, err
	}
	return acceptActivityLeaseControl(ctx, c, nil)
}

func remoteShellSetup(ready message) (*shellSetup, error) {
	setup := ready.Setup
	if setup == nil {
		return nil, fmt.Errorf("remote daemon endpoint missing")
	}
	if !validDaemonDataAddress(setup.Daemon.DataAddress) || len(setup.Daemon.Token) != 64 {
		return nil, fmt.Errorf("invalid daemon endpoint")
	}
	if setup.Target.Instance == 0 || validOptionalSession(setup.Target.Name) != nil {
		return nil, fmt.Errorf("invalid remote shell target")
	}
	return setup, checkPeerVersion(setup.Daemon.Version, "daemon")
}

func remoteSetupExit(pipes *transportio.Process) error {
	// EOF can precede stderr and exit-status. Bound the remaining diagnostics
	// on this failed connection.
	timer := time.AfterFunc(3*time.Second, func() { pipes.Close() })
	defer timer.Stop()
	_ = pipes.CloseWrite()
	if err := pipes.Wait(); err != nil {
		return fmt.Errorf("remote shell setup: %w", err)
	}
	return fmt.Errorf("remote shell setup ended before the handshake completed: %w", io.EOF)
}
