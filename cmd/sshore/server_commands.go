package main

import (
	"bytes"
	"context"
	"encoding/binary"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	"github.com/jay-waves/sshore/internal/release"
	deployment "github.com/jay-waves/sshore/internal/release/remote"
	"github.com/jay-waves/sshore/internal/shell"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/term"
	"github.com/jay-waves/sshore/internal/termui"
)

const remoteServiceCommand = "service"

type countReader struct {
	io.Reader
	count *atomic.Int64
}

func (r countReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.count.Add(int64(n))
	return n, err
}

// The first byte identifies the startup protocol. Zero was the legacy
// process-ready marker, sent before the server read the request.
const remoteServiceHelloV1 = byte(1)

var errRemoteServiceProtocol = errors.New("remote service protocol does not match this client")

type remoteServiceHello struct {
	Release string   `json:"release"`
	Host    hostInfo `json:"host"`
}

type remoteServiceRequest struct {
	onHost      func(hostInfo)
	Compression string              `json:"compression,omitempty"`
	Argv        []string            `json:"argv,omitempty"`
	TaskIDs     []TaskID            `json:"task_ids,omitempty"`
	Mount       *mountExportRequest `json:"mount,omitempty"`
	Release     string              `json:"release"`
	Operation   string              `json:"operation"`
	Mode        string              `json:"mode,omitempty"`
	Name        string              `json:"name,omitempty"`
	Directory   string              `json:"directory,omitempty"`
	Instance    TaskID              `json:"instance,omitzero"`
}

func startHostService(ctx context.Context, route options, req remoteServiceRequest) (*sshio.Process, error) {
	conn := remoteService(sshConnectionOptions(route), req)
	return sshio.Start(ctx, withSSHDiagnostics(conn, os.Stderr, nil), os.Stderr)
}

func remoteService(connection sshio.Options, req remoteServiceRequest) sshio.Options {
	req.Release = version
	connection.OpenCommand = func(ctx context.Context, client *sshio.Client, diagnostic io.Writer) (*sshio.Process, error) {
		destination := client.Destination()
		endpoint := deploymentEndpoint{
			Host:        connection.Host,
			Destination: deploymentDestination{destination.User, destination.Host, destination.Port},
		}
		return endpoint.openService(ctx, client, req, diagnostic)
	}
	return connection
}

func (e deploymentEndpoint) openService(ctx context.Context, client *sshio.Client, req remoteServiceRequest, diagnostic io.Writer) (*sshio.Process, error) {
	if !release.Valid(version) {
		return nil, fmt.Errorf("remote services require a full ssho release, got %q", version)
	}
	id, err := deploymentClientID()
	if err != nil {
		return nil, err
	}
	cached, err := e.cached()
	if err != nil {
		return nil, err
	}
	install := req.Operation != "daemon-admin"
	var previous string
	var launchErr error
	var pending *launchDiagnostics
	if cached.Home != "" && cached.CheckedClient == id {
		previous, err = deployment.Command(cached.Home, id, version, remoteServiceCommand)
		if err != nil {
			return nil, err
		}
		pending = &launchDiagnostics{}
		process, err := startRemoteService(ctx, client, previous, req, pending)
		if err == nil {
			pending.forward(diagnostic)
			return process, nil
		}
		if _, exited := errors.AsType[exitStatusError](err); !exited && !errors.Is(err, errRemoteServiceProtocol) {
			pending.forward(diagnostic)
			return nil, err
		}
		launchErr = err
	}

	progressOut := diagnostic
	if _, ok := diagnostic.(*shellDiagnostics); ok {
		progressOut = os.Stderr
	}
	track := func(label string, size int64, source io.Reader, transfer func(io.Reader) error) error {
		return termui.RunProgress(progressOut, label, size, func(count *atomic.Int64) error {
			return transfer(countReader{Reader: source, count: count})
		})
	}
	progress := release.AssetProgress{
		Start: func(name string) {
			if progressOut != nil {
				logutil.New(progressOut).Info(fmt.Sprintf("Downloading %s", name))
			}
		},
		Transfer: func(name string, size int64, source io.Reader, read func(io.Reader) error) error {
			return track("Download "+name, size, source, read)
		},
	}
	upload := func(size int64, source io.Reader, send func(io.Reader) error) error {
		return track("Deploy server "+version+" to "+e.Host, size, source, send)
	}
	resolved, uploaded, err := deployment.Prepare(ctx, client, id, version, deploymentReleaseBase, install, progress, upload, func(versions []string) error {
		return clearIdleRemoteReleases(ctx, client, e.Host, id, versions)
	})
	if err != nil {
		if pending != nil && !errors.Is(err, deployment.ErrMissing) {
			pending.forward(diagnostic)
			err = errors.Join(launchErr, err)
		}
		return nil, err
	}
	command, err := deployment.Command(resolved, id, version, remoteServiceCommand)
	if err != nil {
		return nil, err
	}
	// An existing executable that failed to start must surface the original
	// error. Retry only after upload or discovery of a different path.
	if command == previous && !uploaded {
		pending.forward(diagnostic)
		return nil, launchErr
	}
	if uploaded {
		auditClient(slog.LevelInfo, "remote_service_deployed", map[string]any{"version": version})
	}
	if install {
		if err := e.remember(resolved, id); err != nil {
			return nil, err
		}
	}
	return startRemoteService(ctx, client, command, req, diagnostic)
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
	if err := checkReleaseVersions(req.Release, hello.Release, "remote service"); err != nil {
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
	if deployedStateRoot() == "" {
		return fmt.Errorf("remote service must run from a deployment directory")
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
	if req.Operation != "daemon-admin" {
		if err := checkDeploymentAdmission(); err != nil {
			if req.Operation != "shell-command" {
				_ = writeMessage(os.Stdout, message{Type: "fatal", SoftwareVersion: version, Error: err.Error()})
			}
			return err
		}
	}
	return serveRemoteRequest(req)
}

func runShellCommand(o options) (int, error) {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if o.local {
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
	req.Compression = term.OutputCodec
	connection := remoteService(sshConnectionOptions(o), req)
	p, err := sshio.Start(ctx, withSSHDiagnostics(connection, os.Stderr, nil), os.Stderr)
	if err != nil {
		return 1, err
	}
	defer p.CloseAndWait()

	go func() {
		if err := sendShellInput(p, input); err != nil {
			_ = p.CloseWrite()
		}
	}()
	ready, err := readMessage(p)
	if err != nil {
		return 1, fmt.Errorf("shell command handshake: %w", err)
	}
	if err := checkPeerVersion(ready.SoftwareVersion, "shell command service"); err != nil {
		return 1, err
	}
	if ready.Type != "shell_command_ready" || ready.Compression != req.Compression {
		return 1, fmt.Errorf("shell command service did not negotiate requested compression %q", req.Compression)
	}
	output := term.NewOutputReader(p)
	if _, err := io.Copy(os.Stdout, output); err != nil {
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
	path, args, err := shell.Command(shell.DefaultPath(os.Environ(), ""), argv, false, false)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, path, args...)
	shell.ConfigureCommand(cmd)
	cmd.Dir = cwd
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

const shellInputChunk = 32 * 1024

// A zero-length frame closes only the child's stdin. The SSH channel stays
// open so the service can tell normal input EOF from loss of the client.
func sendShellInput(out io.Writer, input io.Reader) error {
	frame := make([]byte, 2+shellInputChunk)
	for {
		n, err := input.Read(frame[2:])
		if n != 0 {
			binary.BigEndian.PutUint16(frame, uint16(n))
			if writeErr := writeFull(out, frame[:2+n]); writeErr != nil {
				return writeErr
			}
		}
		if err == io.EOF {
			return writeFull(out, []byte{0, 0})
		}
		if err != nil {
			return err
		}
	}
}

func serveShellCommand(req remoteServiceRequest) error {
	if req.Compression != "" {
		if req.Compression != term.OutputCodec {
			return fmt.Errorf("unsupported shell command compression %q", req.Compression)
		}
		if err := writeMessage(os.Stdout, message{Type: "shell_command_ready", SoftwareVersion: version, Compression: req.Compression}); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var cmd *exec.Cmd
	var err error
	cmd, err = shellCommand(ctx, req.Directory, req.Argv)
	if err != nil {
		return err
	}
	input, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer writer.Close()
	cmd.Stdin = input
	if req.Compression != "" {
		cmd.Stdout = term.NewOutputWriter(os.Stdout)
	}
	err = cmd.Start()
	_ = input.Close()
	if err != nil {
		return err
	}
	go func() {
		defer cancel()
		frame := make([]byte, shellInputChunk)
		var header [2]byte
		for {
			if _, err := io.ReadFull(os.Stdin, header[:]); err != nil {
				return
			}
			size := int(binary.BigEndian.Uint16(header[:]))
			if size == 0 {
				_ = writer.Close()
				_, _ = os.Stdin.Read(header[:])
				return
			}
			if size > len(frame) {
				return
			}
			if _, err := io.ReadFull(os.Stdin, frame[:size]); err != nil {
				return
			}
			// Programs may close stdin while continuing to produce output.
			_ = writeFull(writer, frame[:size])
		}
	}()
	return cmd.Wait()
}
