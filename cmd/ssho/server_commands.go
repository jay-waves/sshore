package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jay-waves/sshore/internal/shellcmd"
	sshio "github.com/jay-waves/sshore/internal/ssh"
)

const dialCommand = "ssho dial --stdio"

// The first byte identifies the startup protocol. Zero was the legacy
// process-ready marker, sent before the server read the request.
const dialHelloV1 = byte(1)

var errDialProtocol = errors.New("remote service protocol does not match this client")
var errDialUnavailable = errors.New("remote ssho dial --stdio unavailable")

type dialHello struct {
	ProtocolVersion uint32   `json:"protocol_version"`
	Host            HostInfo `json:"host"`
}

type dialRequest struct {
	onHost          func(HostInfo)
	Mount           *PeerTask     `json:"mount,omitempty"`
	Argv            []string      `json:"argv,omitempty"`
	Plan            *shutdownPlan `json:"plan,omitempty"`
	ProtocolVersion uint32        `json:"protocol_version"`
	Operation       string        `json:"operation"`
	Mode            string        `json:"mode,omitempty"`
	Ref             string        `json:"ref,omitempty"`
	Directory       string        `json:"directory,omitempty"`
	Instance        TaskID        `json:"instance,omitzero"`
}

func dialDestination(ctx context.Context, host string, ssh []string, req dialRequest) (*sshio.Process, error) {
	debugf("opening host service: host=%s operation=%s", host, req.Operation)
	conn := withDial(sshConnectionOptions(accountRoute{host: host, ssh: ssh}), req)
	return openAccountChannel(ctx, withSSHDiagnostics(conn, os.Stderr), os.Stderr)
}

func withDial(connection sshio.Options, req dialRequest) sshio.Options {
	connection.OpenCommand = func(ctx context.Context, client *sshio.Client, diagnostic io.Writer) (*sshio.Process, error) {
		process, err := startDial(ctx, client, req, diagnostic)
		if err != nil {
			if errors.Is(err, errDialProtocol) || errors.Is(err, errDialUnavailable) {
				return nil, err
			}
			return nil, fmt.Errorf("cannot start remote %s: %w", dialCommand, err)
		}
		return process, nil
	}
	return connection
}

func startDial(ctx context.Context, client *sshio.Client, req dialRequest, diagnostic io.Writer) (_ *sshio.Process, result error) {
	debugf("starting remote service command: operation=%s", req.Operation)
	process, err := client.Start(dialCommand, diagnostic)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errDialUnavailable, err)
	}
	startup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	stop := context.AfterFunc(startup, func() { _ = process.Close() })
	defer stop()
	defer func() {
		if result != nil {
			_ = process.CloseAndWait()
		}
	}()
	_, err = exchangeDial(process, req)
	if err != nil {
		if startup.Err() != nil {
			return nil, fmt.Errorf("%w: remote service startup: %w", errDialUnavailable, startup.Err())
		}
		return nil, err
	}
	return process, nil
}

// exchangeDial reads the greeting, checks the protocol, and writes one request.
func exchangeDial(stream io.ReadWriter, req dialRequest) (HostInfo, error) {
	var ready [1]byte
	if _, err := io.ReadFull(stream, ready[:]); err != nil {
		return HostInfo{}, fmt.Errorf("%w: remote service did not acknowledge startup: %w", errDialUnavailable, err)
	}
	if ready[0] != dialHelloV1 {
		return HostInfo{}, errDialProtocol
	}
	var hello dialHello
	if err := readControlJSON(stream, &hello); err != nil {
		return HostInfo{}, fmt.Errorf("%w: read remote service greeting: %w", errDialUnavailable, err)
	}
	if err := checkPeerProtocol(hello.ProtocolVersion, "remote service"); err != nil {
		return HostInfo{}, fmt.Errorf("%w: %v", errDialProtocol, err)
	}
	debugf("remote service ready: operation=%s protocol=%d host=%s", req.Operation, hello.ProtocolVersion, hello.Host.Hostname)
	req.ProtocolVersion = protocolVersion
	if err := writeControlJSON(stream, req); err != nil {
		return HostInfo{}, err
	}
	if req.onHost != nil {
		req.onHost(hello.Host)
	}
	return hello.Host, nil
}

func remoteDaemonEndpoint(ctx context.Context, client *sshio.Client) (Daemon, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	process, err := startDial(ctx, client, dialRequest{
		Operation: "resolve",
	}, os.Stderr)
	if err != nil {
		return Daemon{}, err
	}
	var record Daemon
	if err := readControlJSON(process, &record); err != nil {
		_ = process.CloseAndWait()
		return Daemon{}, fmt.Errorf("read remote daemon endpoint: %w", err)
	}
	if err := process.Wait(); err != nil {
		return Daemon{}, fmt.Errorf("remote daemon endpoint: %w", err)
	}
	if record.UID != "" {
		if !validOpaqueUID(record.UID) || !validDaemonAddress(record.ControlAddress) || len(record.Token) != 64 {
			return Daemon{}, errors.New("invalid remote daemon endpoint")
		}
		if err := checkPeerProtocol(record.ProtocolVersion, "remote daemon"); err != nil {
			return Daemon{}, err
		}
	}
	return record, nil
}

func runShellCommand(o shellRequest) (int, error) {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if o.route.wslDistribution != "" {
		o.route.host = o.route.wslDistribution
	} else if o.route.local {
		cmd := shellcmd.Command{Directory: o.start.directory, Argv: o.start.argv}
		return commandResult(cmd.Run(ctx, os.Stdin, os.Stdout, os.Stderr))
	}
	req := dialRequest{Operation: "exec", Directory: o.start.directory, Argv: o.start.argv}
	return runRemoteShellCommand(ctx, o.route, req, os.Stdin)
}

func runRemoteShellCommand(ctx context.Context, o accountRoute, req dialRequest, input io.Reader) (int, error) {
	connection := withDial(sshConnectionOptions(o), req)
	p, err := openAccountChannel(ctx, withSSHDiagnostics(connection, os.Stderr), os.Stderr)
	if err != nil {
		return 1, err
	}
	defer p.CloseAndWait()
	go func() {
		_, _ = io.Copy(p, input)
		_ = p.CloseWrite()
	}()
	if _, err := io.Copy(os.Stdout, p); err != nil {
		return 1, err
	}
	err = p.Wait()
	if exit, ok := errors.AsType[exitStatusError](err); ok {
		return exit.ExitStatus(), nil
	}
	return commandResult(err)
}

func commandResult(err error) (int, error) { return shellcmd.Result(err) }

func serveShellCommand(ctx context.Context, req dialRequest, input io.Reader, output, diagnostic io.Writer) error {
	return (shellcmd.Command{Directory: req.Directory, Argv: req.Argv}).Run(ctx, input, output, diagnostic)
}
