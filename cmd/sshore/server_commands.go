package main

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jay-waves/sshore/internal/shell"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/wsl"
)

const remoteServiceCommand = "service"
const remoteServiceSSHCommand = "ssho service"

// The first byte identifies the startup protocol. Zero was the legacy
// process-ready marker, sent before the server read the request.
const remoteServiceHelloV1 = byte(1)

var errRemoteServiceProtocol = errors.New("remote service protocol does not match this client")

type remoteServiceHello struct {
	Release string   `json:"release"`
	Host    hostInfo `json:"host"`
}

type remoteServiceRequest struct {
	onHost    func(hostInfo)
	Argv      []string            `json:"argv,omitempty"`
	Mount     *mountExportRequest `json:"mount,omitempty"`
	Peer      *peerRecord         `json:"peer,omitempty"`
	Snapshot  *daemonSnapshot     `json:"snapshot,omitempty"`
	Release   string              `json:"release"`
	Operation string              `json:"operation"`
	Mode      string              `json:"mode,omitempty"`
	Name      string              `json:"name,omitempty"`
	Directory string              `json:"directory,omitempty"`
	Instance  TaskID              `json:"instance,omitzero"`
}

func startHostService(ctx context.Context, route options, req remoteServiceRequest) (*sshio.Process, error) {
	conn := remoteService(sshConnectionOptions(route), req)
	return sshio.Start(ctx, withSSHDiagnostics(conn, os.Stderr, nil), os.Stderr)
}

func remoteService(connection sshio.Options, req remoteServiceRequest) sshio.Options {
	req.Release = version
	connection.OpenCommand = func(ctx context.Context, client *sshio.Client, diagnostic io.Writer) (*sshio.Process, error) {
		process, err := startRemoteService(ctx, client, remoteServiceSSHCommand, req, diagnostic)
		if err != nil {
			if errors.Is(err, errRemoteServiceProtocol) {
				return nil, err
			}
			return nil, fmt.Errorf("cannot start remote ssho service; ensure ssho is installed and on PATH, or install/upgrade it with ssh/scp: %w", err)
		}
		return process, nil
	}
	return connection
}

func startRemoteService(ctx context.Context, client *sshio.Client, command string, req remoteServiceRequest, diagnostic io.Writer) (_ *sshio.Process, result error) {
	process, err := client.Start(command, diagnostic)
	if err != nil {
		return nil, err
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
	var ready [1]byte
	if _, err = io.ReadFull(process, ready[:]); err != nil {
		if startup.Err() != nil {
			return nil, fmt.Errorf("remote service startup: %w", startup.Err())
		}
		if exit := process.Wait(); exit != nil {
			return nil, fmt.Errorf("remote service startup: %w", exit)
		}
		return nil, fmt.Errorf("remote service did not acknowledge startup: %w", err)
	}
	if ready[0] != remoteServiceHelloV1 {
		return nil, errRemoteServiceProtocol
	}
	var hello remoteServiceHello
	if err := readControlJSON(process, &hello); err != nil {
		return nil, fmt.Errorf("read remote service greeting: %w", err)
	}
	if err := checkVersionCompatibility(req.Release, hello.Release, "remote service"); err != nil {
		return nil, fmt.Errorf("%w: %v", errRemoteServiceProtocol, err)
	}
	if err := writeControlJSON(process, req); err != nil {
		return nil, err
	}
	if req.onHost != nil {
		req.onHost(hello.Host)
	}
	return process, nil
}

func remoteDaemonEndpoint(ctx context.Context, client *sshio.Client) (daemonRecord, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	process, err := startRemoteService(ctx, client, remoteServiceSSHCommand, remoteServiceRequest{
		Release: version, Operation: "daemon-endpoint",
	}, os.Stderr)
	if err != nil {
		return daemonRecord{}, err
	}
	var record daemonRecord
	if err := readControlJSON(process, &record); err != nil {
		_ = process.CloseAndWait()
		return daemonRecord{}, fmt.Errorf("read remote daemon endpoint: %w", err)
	}
	if err := process.Wait(); err != nil {
		return daemonRecord{}, fmt.Errorf("remote daemon endpoint: %w", err)
	}
	if record.UID != "" {
		if !validOpaqueUID(record.UID) || !validDaemonControlAddress(record.ControlAddress) || len(record.Token) != 64 {
			return daemonRecord{}, errors.New("invalid remote daemon endpoint")
		}
		if record.Version != version {
			return daemonRecord{}, fmt.Errorf("peer control requires release %s; remote daemon is %q", version, record.Version)
		}
	}
	return record, nil
}

// Hold early stderr until it is clear whether the attempt needs provisioning.
type launchDiagnostics struct {
	mu  sync.Mutex
	buf bytes.Buffer
	out io.Writer
}

func (d *launchDiagnostics) Write(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.out != nil {
		return d.out.Write(p)
	}
	_, _ = d.buf.Write(p[:min(len(p), (16<<10)-d.buf.Len())])
	return len(p), nil
}

func (d *launchDiagnostics) forward(out io.Writer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if out == nil {
		out = io.Discard
	}
	d.out = out
	_, _ = d.buf.WriteTo(out)
}

func runRemoteService(args []string) error {
	if len(args) != 0 {
		return usage("invalid remote service request")
	}
	if err := writeFull(os.Stdout, []byte{remoteServiceHelloV1}); err != nil {
		return err
	}
	if err := writeControlJSON(os.Stdout, remoteServiceHello{
		Release: version, Host: hostInfo{Hostname: localHostname()},
	}); err != nil {
		return err
	}
	var req remoteServiceRequest
	if err := readControlJSON(os.Stdin, &req, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("invalid remote service request: %w", err)
	}
	if err := checkPeerVersion(req.Release, "client"); err != nil {
		_ = writeMessage(os.Stdout, message{Type: "fatal", SoftwareVersion: version, Error: err.Error()})
		return err
	}
	return serveRemoteRequest(req)
}

func runShellCommand(o options) (int, error) {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if o.local {
		if o.wslDistribution != "" {
			var words []string
			for _, arg := range o.argv {
				words = append(words, shell.QuotePOSIX(arg))
			}
			command := "sh -lc " + shell.QuotePOSIX(strings.Join(words, " "))
			code, err := wsl.Run(ctx, o.wslDistribution, command, os.Stdin, os.Stdout, os.Stderr)
			return int(code), err
		}
		cmd, err := shellCommand(ctx, o.startupDirectory, o.argv)
		if err != nil {
			return commandResult(err)
		}
		cmd.Stdin = os.Stdin
		return commandResult(cmd.Run())
	}
	req := remoteServiceRequest{Operation: "shell-command", Directory: o.startupDirectory, Argv: o.argv}
	return runRemoteShellCommand(ctx, o, req, os.Stdin)
}

func runRemoteShellCommand(ctx context.Context, o options, req remoteServiceRequest, input io.Reader) (int, error) {
	connection := remoteService(sshConnectionOptions(o), req)
	p, err := sshio.Start(ctx, withSSHDiagnostics(connection, os.Stderr, nil), os.Stderr)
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

func shellCommand(ctx context.Context, directory string, argv []string) (*exec.Cmd, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, usage("expected a command")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	cwd, err = shell.ResolveStartupDirectory(cwd, directory)
	if err != nil {
		return nil, err
	}
	env := os.Environ()
	process, err := shell.Build(env, "", cwd, argv, false, false)
	if err != nil {
		return nil, err
	}
	cmd := process.ExecCommand(ctx)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd, nil
}

func commandResult(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		if code := exit.ExitCode(); code >= 0 {
			return code, nil
		}
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal()), nil
		}
	}
	return 1, err
}

func serveShellCommand(req remoteServiceRequest) error {
	cmd, err := shellCommand(context.Background(), req.Directory, req.Argv)
	if err != nil {
		return err
	}
	cmd.Stdin = os.Stdin
	return cmd.Run()
}
