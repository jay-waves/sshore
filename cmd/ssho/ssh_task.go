package main

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/term"
	"github.com/jay-waves/sshore/internal/workerargs"
	"golang.org/x/crypto/ssh"
	xterm "golang.org/x/term"
)

// The foreground client owns the SSH transport across its same-host switches.
func openRemoteShellTransport(ctx context.Context, o *clientTarget, transports clientTransports) (net.Conn, error) {
	req := shellDialRequest(&o.request)
	var hostname string
	req.onHost = func(info HostInfo) { hostname = info.Hostname }
	connection := sshConnectionOptions(o.request.route)
	// Mount lookup applies to this launch. Later shell switches and
	// reconnections use their own session route.
	o.request.route.mountDestination = nil
	// Cancellation covers setup. Once open, the transport lives until the client releases it.
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopSetup := context.AfterFunc(ctx, cancel)
	defer stopSetup()
	diagnostics := &shellDiagnostics{}
	if o.request.route.wslDistribution != "" {
		connection.Host = o.request.route.wslDistribution
	} else if o.reconnecting {
		connection.RequireKnownHost = true
		connection.Confirm, connection.Secret = nil, nil
	}
	client, err := dialAccount(lifetime, withSSHDiagnostics(connection, diagnostics), diagnostics)
	if err != nil {
		cancel()
		return nil, err
	}
	stopClient := context.AfterFunc(lifetime, func() { client.Close() })
	pipes, err := startDial(lifetime, client, req, diagnostics)
	if err != nil {
		if o.request.route.wslDistribution == "" && canPlainRemoteShell(o.request) && plainShellCause(err) && stopClient() {
			cancel()
			return nil, &plainRemoteShell{client}
		}
		cancel()
		return nil, err
	}
	destination := pipes.Destination()
	closeGuest := func() { cancel(); _ = pipes.CloseAndWait() }
	ready, err := negotiateSetup(pipes)
	if err != nil {
		if errors.Is(err, io.EOF) {
			err = remoteSetupExit(pipes)
		}
		closeGuest()
		return nil, err
	}
	diagnostics.mu.Lock()
	diagnostics.finished = true
	diagnostics.mu.Unlock()
	setup, err := remoteShellSetup(ready)
	if err != nil {
		closeGuest()
		return nil, err
	}
	if o.request.start == nil && o.request.instance != 0 && o.request.instance != setup.Instance {
		closeGuest()
		return nil, fmt.Errorf("shell instance changed; refresh with ssho pslist")
	}
	info := ready.AdvertisedHost()
	info.Hostname = hostname
	info.User, info.Address, info.Port = destination.User, destination.ObservedAddress(""), destination.Port
	if ready.Host != nil && ready.Host.SSHServer != "" {
		info.Address = destination.ObservedAddress(ready.Host.SSHServer)
	}
	o.hostInfo = info
	host := o.request.route.host
	go func() {
		var shells []Shell
		if err := json.UnmarshalRead(io.LimitReader(pipes, daemonBodyLimit), &shells); err == nil && shells != nil {
			_ = syncObservedShells(host, info, shells)
		}
	}()
	o.request.instance = setup.Instance
	open := func(ctx context.Context, uid TaskID) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		channel, err := pipes.DialTCP(ctx, setup.Daemon.DataAddress)
		if err != nil {
			return nil, err
		}
		return openDaemonData(ctx, channel, setup.Daemon, dataTask, uid)
	}
	closeTask := closeGuest
	if o.request.start != nil {
		stop, done, err := claimShellOwner(lifetime, func() (net.Conn, error) { return open(ctx, setup.Instance) }, setup.Instance)
		if err != nil {
			closeGuest()
			return nil, err
		}
		go func() { <-done; cancel() }()
		closeTask = func() { stop(); closeGuest() }
	}
	return transports.openTaskStream(ctx, o, clientTransport{open: open, close: closeTask, abort: cancel,
		endpoint: setup.Daemon, dialControl: func(ctx context.Context) (net.Conn, error) { return pipes.DialTCP(ctx, setup.Daemon.ControlAddress) },
	})
}

func shellDialRequest(o *shellRequest) dialRequest {
	req := dialRequest{Operation: "shell", Mode: "attach", Ref: o.instance.String(), Instance: o.instance}
	if o.start != nil {
		req.Mode, req.Directory = "new", o.start.directory
	}
	return req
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

func claimShellOwner(ctx context.Context, open func() (net.Conn, error), instance TaskID) (func(), <-chan struct{}, error) {
	c, err := open()
	if err != nil {
		return nil, nil, err
	}
	handshake := time.AfterFunc(5*time.Second, func() { c.Close() })
	defer handshake.Stop()
	if err := writeControlJSON(c, shellOwner{requestHeader("shell_owner"), instance}); err != nil {
		c.Close()
		return nil, nil, err
	}
	return acceptActivityLeaseControl(ctx, c, nil)
}

func remoteShellSetup(ready setupReady) (*ShellSetup, error) {
	setup := ready.Setup
	if setup == nil {
		return nil, fmt.Errorf("remote daemon endpoint missing")
	}
	if !validDaemonAddress(setup.Daemon.ControlAddress) || !validDaemonAddress(setup.Daemon.DataAddress) || len(setup.Daemon.Token) != 64 {
		return nil, fmt.Errorf("invalid daemon endpoint")
	}
	if setup.Instance == 0 {
		return nil, fmt.Errorf("invalid remote shell target")
	}
	return setup, checkPeerProtocol(setup.Daemon.ProtocolVersion, "daemon")
}

func remoteSetupExit(pipes *sshio.Process) error {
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

// A failed service probe can leave the authenticated connection usable.
type plainRemoteShell struct{ client *sshio.Client }

func (*plainRemoteShell) Error() string { return "plain remote shell" }

func canPlainRemoteShell(o shellRequest) bool {
	return o.start != nil && !o.route.local && o.instance == 0 && !o.start.pin && !o.start.noLogin && !o.start.noProfile
}

func plainShellCause(err error) bool {
	return errors.Is(err, errDialProtocol) || errors.Is(err, errDialUnavailable)
}

func runPlainShellWorker(args []string) (int, error) {
	if len(args) < 3 {
		return 2, usage("invalid plain shell worker request")
	}
	sshCount, err := strconv.Atoi(args[2])
	if err != nil || sshCount < 0 || sshCount > len(args)-3 {
		return 2, usage("invalid plain shell worker SSH arguments")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	return runPlainRemoteShell(ctx, shellRequest{
		route: accountRoute{host: args[0], sshDirectory: args[1], ssh: args[3 : 3+sshCount]},
		start: &shellStart{argv: args[3+sshCount:]},
	}, nil)
}

func runPlainRemoteShell(ctx context.Context, o shellRequest, client *sshio.Client) (int, error) {
	logutil.New(os.Stderr).Warn("Remote ssho is unavailable or incompatible. Starting a plain shell; detach, mount, and tunnel are unavailable.")
	if o.route.wslDistribution != "" {
		path, err := nativeWorkerPath("ssho-pty")
		if err != nil {
			return 1, err
		}
		args, err := workerargs.Encode(plainWSLWorkerArgs{
			Distribution: o.route.wslDistribution, Command: o.start.argv,
		})
		if err != nil {
			return 1, err
		}
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		return commandResult(cmd.Run())
	}
	return runPlainSSH(ctx, o, client)
}

type plainWSLWorkerArgs struct {
	Distribution string   `arg:"--plain-wsl,required"`
	Command      []string `arg:"--"`
}

func runPlainSSH(ctx context.Context, o shellRequest, client *sshio.Client) (int, error) {
	// A server can close the connection after rejecting the probe. Only retry
	// opening a channel, never a PTY or a command that may already have run.
	reuse := client != nil
	if !reuse {
		var err error
		client, err = sshio.Dial(ctx, withSSHDiagnostics(sshConnectionOptions(o.route), os.Stderr))
		if err != nil {
			return 1, err
		}
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	session, err := client.NewSession()
	if err != nil {
		if reuse && ctx.Err() == nil && sshio.IsConnectionLoss(err) {
			client.Close()
			return runPlainSSH(ctx, o, nil)
		}
		return 1, err
	}
	defer session.Close()
	input, output := int(os.Stdin.Fd()), int(os.Stdout.Fd())
	cols, rows, err := xterm.GetSize(output)
	if err != nil || cols <= 0 || rows <= 0 {
		cols, rows, _ = xterm.GetSize(input)
		if cols <= 0 || rows <= 0 {
			cols, rows = 80, 24
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := session.StdinPipe()
	if err != nil {
		return 1, err
	}
	session.Stdout, session.Stderr = os.Stdout, os.Stdout
	name := os.Getenv("TERM")
	if name == "" || name == "dumb" {
		name = "xterm-256color"
	}
	if err = session.RequestPty(name, rows, cols, ssh.TerminalModes{ssh.ECHO: 1, ssh.TTY_OP_ISPEED: 14400, ssh.TTY_OP_OSPEED: 14400}); err != nil {
		return 1, err
	}
	if len(o.start.argv) == 0 {
		err = session.Shell()
	} else {
		words := make([]string, len(o.start.argv))
		for i, arg := range o.start.argv {
			words[i] = sys.QuotePOSIX(arg)
		}
		err = session.Start("sh -lc " + sys.QuotePOSIX(strings.Join(words, " ")))
	}
	if err != nil {
		return 1, err
	}
	if o.redirectedPTY || !xterm.IsTerminal(input) || !xterm.IsTerminal(output) {
		go func() { _, _ = io.Copy(stream, os.Stdin); _ = stream.Close() }()
	} else {
		restore, err := term.RawConsole()
		if err != nil {
			return 1, err
		}
		defer func() { restore(); _ = term.FlushInput() }()
		defer term.SetTitle("ssho: " + o.route.host)()
		resize := make(chan term.ResizeEvent, 1)
		stop, err := term.StartShellKeyboard(ctx, func(data []byte, err error) {
			if len(data) > 0 {
				_, _ = stream.Write(data)
			}
			if err != nil {
				_ = stream.Close()
			}
		}, resize)
		if err != nil {
			return 1, err
		}
		defer func() { cancel(); stop() }()
		go func() {
			for {
				if c, r, err := xterm.GetSize(output); err == nil && c > 0 && r > 0 && (c != cols || r != rows) {
					if session.WindowChange(r, c) != nil {
						return
					}
					cols, rows = c, r
				}
				select {
				case <-ctx.Done():
					return
				case <-resize:
				}
			}
		}()
	}
	err = session.Wait()
	if ctx.Err() != nil {
		return 130, ctx.Err()
	}
	if err == nil {
		return 0, nil
	}
	if exit, ok := errors.AsType[*ssh.ExitError](err); ok && exit.Signal() == "" {
		return exit.ExitStatus(), nil
	}
	return 255, err
}
