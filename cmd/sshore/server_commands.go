package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/wsl"
)

const remoteServiceCommand = "service"
const remoteServiceSSHCommand = "ssho service"

// The first byte identifies the startup protocol. Zero was the legacy
// process-ready marker, sent before the server read the request.
const remoteServiceHelloV1 = byte(1)

var errRemoteServiceProtocol = errors.New("remote service protocol does not match this client")
var errRemoteServiceUnavailable = errors.New("remote ssho service unavailable")

type remoteServiceHello struct {
	ProtocolVersion uint32   `json:"protocol_version"`
	Host            hostInfo `json:"host"`
}

type remoteServiceRequest struct {
	onHost          func(hostInfo)
	Argv            []string        `json:"argv,omitempty"`
	Snapshot        *daemonSnapshot `json:"snapshot,omitempty"`
	ProtocolVersion uint32          `json:"protocol_version"`
	Operation       string          `json:"operation"`
	Mode            string          `json:"mode,omitempty"`
	Ref             string          `json:"ref,omitempty"`
	Directory       string          `json:"directory,omitempty"`
	Instance        TaskID          `json:"instance,omitzero"`
}

func startHostService(ctx context.Context, route options, req remoteServiceRequest) (*sshio.Process, error) {
	debugf("opening SSH host service: host=%s operation=%s", route.host, req.Operation)
	conn := remoteService(sshConnectionOptions(route), req)
	return sshio.Start(ctx, withSSHDiagnostics(conn, os.Stderr, nil), os.Stderr)
}

type hostServiceStream interface {
	io.ReadWriteCloser
	CloseAndWait() error
	Wait() error
}

func startDestinationService(ctx context.Context, host string, ssh []string, req remoteServiceRequest) (hostServiceStream, error) {
	if registeredWSL(host) {
		debugf("opening WSL host service: distribution=%s operation=%s", host, req.Operation)
		if len(ssh) != 0 {
			return nil, usage("WSL distributions do not accept SSH options")
		}
		stream, err := startWSLHostService(ctx, host, req)
		return stream, err
	}
	return startHostService(ctx, options{host: host, ssh: ssh}, req)
}

func remoteService(connection sshio.Options, req remoteServiceRequest) sshio.Options {
	connection.OpenCommand = func(ctx context.Context, client *sshio.Client, diagnostic io.Writer) (*sshio.Process, error) {
		process, err := startRemoteService(ctx, client, remoteServiceSSHCommand, req, diagnostic)
		if err != nil {
			if errors.Is(err, errRemoteServiceProtocol) || errors.Is(err, errRemoteServiceUnavailable) {
				return nil, err
			}
			return nil, fmt.Errorf("cannot start remote ssho service; ensure ssho is installed and on PATH, or install/upgrade it with ssh/scp: %w", err)
		}
		return process, nil
	}
	return connection
}

func startRemoteService(ctx context.Context, client *sshio.Client, command string, req remoteServiceRequest, diagnostic io.Writer) (_ *sshio.Process, result error) {
	debugf("starting remote service command: operation=%s", req.Operation)
	process, err := client.Start(command, diagnostic)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errRemoteServiceUnavailable, err)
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
	_, err = exchangeRemoteService(process, req)
	if err != nil {
		if startup.Err() != nil {
			return nil, fmt.Errorf("%w: remote service startup: %w", errRemoteServiceUnavailable, startup.Err())
		}
		return nil, err
	}
	return process, nil
}

// exchangeRemoteService reads the greeting, checks the protocol, and writes one request.
func exchangeRemoteService(stream io.ReadWriter, req remoteServiceRequest) (hostInfo, error) {
	var ready [1]byte
	if _, err := io.ReadFull(stream, ready[:]); err != nil {
		return hostInfo{}, fmt.Errorf("%w: remote service did not acknowledge startup: %w", errRemoteServiceUnavailable, err)
	}
	if ready[0] != remoteServiceHelloV1 {
		return hostInfo{}, errRemoteServiceProtocol
	}
	var hello remoteServiceHello
	if err := readControlJSON(stream, &hello); err != nil {
		return hostInfo{}, fmt.Errorf("%w: read remote service greeting: %w", errRemoteServiceUnavailable, err)
	}
	if err := checkPeerProtocol(hello.ProtocolVersion, "remote service"); err != nil {
		return hostInfo{}, fmt.Errorf("%w: %v", errRemoteServiceProtocol, err)
	}
	debugf("remote service ready: operation=%s protocol=%d host=%s", req.Operation, hello.ProtocolVersion, hello.Host.Hostname)
	req.ProtocolVersion = protocolVersion
	if err := writeControlJSON(stream, req); err != nil {
		return hostInfo{}, err
	}
	if req.onHost != nil {
		req.onHost(hello.Host)
	}
	return hello.Host, nil
}

func remoteDaemonEndpoint(ctx context.Context, client *sshio.Client) (daemonRecord, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	process, err := startRemoteService(ctx, client, remoteServiceSSHCommand, remoteServiceRequest{
		Operation: "daemon-endpoint",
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
		if err := checkPeerProtocol(record.ProtocolVersion, "remote daemon"); err != nil {
			return daemonRecord{}, err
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

func runShellCommand(o options) (int, error) {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if o.local {
		if o.wslDistribution != "" {
			var words []string
			for _, arg := range o.argv {
				words = append(words, sys.QuotePOSIX(arg))
			}
			command := "exec \"${SHELL:-/bin/sh}\""
			if len(words) != 0 {
				command = "sh -lc " + sys.QuotePOSIX(strings.Join(words, " "))
			}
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
	if len(argv) != 0 && argv[0] == "" {
		return nil, usage("expected a command")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	cwd, err = sys.ResolveStartupDirectory(cwd, directory)
	if err != nil {
		return nil, err
	}
	// This path runs a service command without a PTY.
	shell := os.Getenv("SHELL")
	if runtime.GOOS == "windows" {
		shell = cmp.Or(shell, os.Getenv("COMSPEC"), "cmd.exe")
	} else {
		shell = cmp.Or(shell, "/bin/sh")
	}
	cmd := exec.CommandContext(ctx, shell)
	cmd.Dir = cwd
	if len(argv) > 0 {
		name := strings.ToLower(filepath.Base(shell))
		command := argv[0]
		for _, arg := range argv[1:] {
			switch {
			case runtime.GOOS != "windows":
				command += " " + sys.QuotePOSIX(arg)
			case name == "cmd" || name == "cmd.exe":
				if arg == "" || strings.ContainsAny(arg, " \t\"&|<>^()") {
					arg = "\"" + strings.ReplaceAll(arg, "\"", "\\\"") + "\""
				}
				command += " " + arg
			default:
				command += " '" + strings.ReplaceAll(arg, "'", "''") + "'"
			}
		}
		switch {
		case runtime.GOOS == "windows" && (name == "cmd" || name == "cmd.exe"):
			sys.ConfigureCmd(cmd, command)
		case runtime.GOOS == "windows" && (strings.TrimSuffix(name, ".exe") == "pwsh" || strings.TrimSuffix(name, ".exe") == "powershell"):
			cmd.Args = append(cmd.Args, "-NoProfile", "-Command", command+"; exit $LASTEXITCODE")
		default:
			cmd.Args = append(cmd.Args, "-c", command)
		}
	}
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
