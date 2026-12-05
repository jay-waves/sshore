package main

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/ports"
	"github.com/jay-waves/sshore/internal/release"
	deployment "github.com/jay-waves/sshore/internal/release/remote"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/termui"
)

const remoteServiceCommand = "service"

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
	Forward     *ports.Rule         `json:"forward,omitempty"`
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
		endpoint, err := deploymentEndpointFor(connection, client.Destination())
		if err != nil {
			return nil, err
		}
		if req.Operation == "daemon-admin" {
			if saved := os.Getenv(shutdownDestinationEnv); saved != "" {
				var expected deploymentDestination
				if err := json.Unmarshal([]byte(saved), &expected); err != nil || expected != endpoint.Destination {
					return nil, fmt.Errorf("SSH destination for %s changed since deployment", cleanText(endpoint.Host))
				}
			}
		}
		return endpoint.openService(ctx, client, req, diagnostic)
	}
	return connection
}

func (e deploymentEndpoint) openService(ctx context.Context, client *sshio.Client, req remoteServiceRequest, diagnostic io.Writer) (*sshio.Process, error) {
	if !release.Valid(version) {
		return nil, fmt.Errorf("remote services require a full sshore release, got %q", version)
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
	review := req.Operation == "shell" && req.Mode == "new"
	var previous string
	var launchErr error
	var pending *launchDiagnostics
	if cached.Home != "" && cached.CheckedClient == id {
		if review && (!cached.Review || !e.sameRoute(cached)) {
			if err := e.remember(cached.Home, id, true); err != nil {
				return nil, err
			}
		}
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
			return transfer(copyfs.CountReads(source, count))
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
	resolved, uploaded, err := deployment.Prepare(ctx, client, id, version, deploymentReleaseBase, install, progress, upload)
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
		if err := e.remember(resolved, id, review); err != nil {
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
	if err := checkPeerVersion(hello.Release, "remote service"); err != nil {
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
			if req.Operation != "program" && req.Operation != nativeCopyService {
				_ = writeMessage(os.Stdout, message{Type: "fatal", SoftwareVersion: version, Error: err.Error()})
			}
			return err
		}
	}
	return serveRemoteRequest(req)
}
