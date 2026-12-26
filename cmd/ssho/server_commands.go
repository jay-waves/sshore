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
)

const dialCommand = "ssho dial --stdio"

// The first byte identifies the startup protocol. Zero was the legacy
// process-ready marker, sent before the server read the request.
const dialHelloV1 = byte(1)

var errDialProtocol = errors.New("remote service protocol does not match this client")
var errDialUnavailable = errors.New("remote ssho dial --stdio unavailable")

type dialHello struct {
	ProtocolVersion uint32   `json:"protocol_version"`
	Host            hostInfo `json:"host"`
}

type dialRequest struct {
	onHost          func(hostInfo)
	Mount           *PeerTask       `json:"mount,omitempty"`
	Argv            []string        `json:"argv,omitempty"`
	Snapshot        *daemonSnapshot `json:"snapshot,omitempty"`
	ProtocolVersion uint32          `json:"protocol_version"`
	Operation       string          `json:"operation"`
	Mode            string          `json:"mode,omitempty"`
	Ref             string          `json:"ref,omitempty"`
	Directory       string          `json:"directory,omitempty"`
	Instance        TaskID          `json:"instance,omitzero"`
}

func dialDestination(ctx context.Context, host string, ssh []string, req dialRequest) (*sshio.Process, error) {
	debugf("opening host service: host=%s operation=%s", host, req.Operation)
	conn := withDial(sshConnectionOptions(options{host: host, ssh: ssh}), req)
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
func exchangeDial(stream io.ReadWriter, req dialRequest) (hostInfo, error) {
	var ready [1]byte
	if _, err := io.ReadFull(stream, ready[:]); err != nil {
		return hostInfo{}, fmt.Errorf("%w: remote service did not acknowledge startup: %w", errDialUnavailable, err)
	}
	if ready[0] != dialHelloV1 {
		return hostInfo{}, errDialProtocol
	}
	var hello dialHello
	if err := readControlJSON(stream, &hello); err != nil {
		return hostInfo{}, fmt.Errorf("%w: read remote service greeting: %w", errDialUnavailable, err)
	}
	if err := checkPeerProtocol(hello.ProtocolVersion, "remote service"); err != nil {
		return hostInfo{}, fmt.Errorf("%w: %v", errDialProtocol, err)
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
	process, err := startDial(ctx, client, dialRequest{
		Operation: "resolve",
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
	if o.wslDistribution != "" {
		o.host = o.wslDistribution
	} else if o.local {
		cmd, err := shellCommand(ctx, o.startupDirectory, o.argv)
		if err != nil {
			return commandResult(err)
		}
		cmd.Stdin = os.Stdin
		return commandResult(cmd.Run())
	}
	req := dialRequest{Operation: "exec", Directory: o.startupDirectory, Argv: o.argv}
	return runRemoteShellCommand(ctx, o, req, os.Stdin)
}

func runRemoteShellCommand(ctx context.Context, o options, req dialRequest, input io.Reader) (int, error) {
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
		if _, number := sys.ExitSignal(exit); number != 0 {
			return 128 + number, nil
		}
	}
	return 1, err
}

func serveShellCommand(ctx context.Context, req dialRequest, input io.Reader, output, diagnostic io.Writer) error {
	cmd, err := shellCommand(ctx, req.Directory, req.Argv)
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = output, diagnostic
	if f, ok := input.(*os.File); ok {
		cmd.Stdin = f
		return cmd.Run()
	}
	// Wait must not join a read from the SSH channel. The caller sends
	// exit-status and closes the channel only after we return.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		defer stdin.Close()
		io.Copy(stdin, input)
	}()
	return cmd.Wait()
}
