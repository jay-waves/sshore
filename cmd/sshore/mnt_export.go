package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jay-waves/sshore/internal/mnt"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
)

type mntExportRequest struct {
	Peer     peerRecord
	Hostname string
	ReadOnly bool
	Stats    bool
}

func runMntExport(parent context.Context, o ftpOptions, service *resourceService, handoff mountHandoff) error {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	var deadline *time.Timer
	if timeout := time.Duration(o.StartupTimeoutNanos); timeout > 0 {
		deadline = time.AfterFunc(timeout, func() {
			cancel(fmt.Errorf("mount startup timed out after %s (including SSH authentication)", timeout))
		})
		defer deadline.Stop()
	}
	worker, err := nativeWorkerPath("ssho-export")
	if err != nil {
		return err
	}
	args := []string{o.LocalSource, "--ready"}
	if o.ReadOnly {
		args = append(args, "--read-only")
	}
	if o.ExcludeMountTree {
		args = append(args, "--exclude-mount-tree")
	}
	if o.Stats {
		args = append(args, "--stats")
	}
	// Start before authentication so the worker holds the selected root throughout startup.
	workerCtx, stopWorker := context.WithCancel(ctx)
	defer stopWorker()
	cmd := exec.CommandContext(workerCtx, worker, args...)
	sys.DetachWorker(cmd)
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer output.Close()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start ssho-export: %w", err)
	}
	defer func() {
		stopWorker()
		_ = cmd.Wait()
	}()
	// Consume the local root-open acknowledgement before forwarding any SFTP bytes.
	var ready [1]byte
	if _, err := io.ReadFull(output, ready[:]); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return fmt.Errorf("open export root %q: %w", o.LocalSource, err)
	}
	if ready[0] != 'R' {
		return fmt.Errorf("invalid ssho-export readiness byte")
	}
	mount := &mntExportRequest{
		Peer: service.peerTask("mount"), Hostname: o.ExportHost,
		ReadOnly: o.ReadOnly, Stats: o.Stats,
	}
	connection := sshConnectionOptions(options{host: o.Host, ssh: o.SSH})
	connection.Environment = os.Environ()
	connection.Directory = o.SSHDirectory
	connection.Confirm, connection.Secret = service.auth.callbacks()
	req := remoteServiceRequest{Operation: "mnt-export", Mount: mount, onHost: service.observePeer}
	process, err := sshio.Start(ctx, withSSHDiagnostics(remoteService(connection, req), os.Stderr, service.auth), os.Stderr)
	if err != nil {
		return err
	}
	defer process.CloseAndWait()
	mux, err := sshio.NewStreamMux(process, true)
	if err != nil {
		return err
	}
	defer mux.Close()
	control, err := mux.OpenStream()
	if err != nil {
		return err
	}
	defer control.Close()
	data, err := mux.OpenStream()
	if err != nil {
		return err
	}
	// Go owns the authenticated multiplexed stream. Only the worker decodes SFTP.
	var pumps sync.WaitGroup
	pumps.Go(func() {
		defer input.Close()
		if _, err := data.WriteTo(input); err != nil && workerCtx.Err() == nil {
			cancel(fmt.Errorf("send export requests: %w", err))
		}
	})
	pumps.Go(func() {
		defer data.CloseWrite()
		if _, err := io.Copy(data, output); err != nil && workerCtx.Err() == nil {
			cancel(fmt.Errorf("send export replies: %w", err))
		}
	})
	defer func() {
		stopWorker()
		_ = data.Close()
		pumps.Wait()
	}()
	var startup resourceStartup
	if err := readControlJSON(control, &startup); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return fmt.Errorf("remote mount startup: %w", err)
	}
	if startup.Error != "" {
		return fmt.Errorf("remote mount startup: %s", startup.Error)
	}
	if deadline != nil && !deadline.Stop() {
		<-ctx.Done()
		return context.Cause(ctx)
	}
	service.record.Remote, service.record.Mountpoint = o.LocalSource, startup.Mountpoint
	stop := func() error {
		if err := writeControlJSON(control, "kill"); err != nil {
			return err
		}
		var result resourceReply
		if err := readControlJSON(control, &result); err != nil {
			return err
		}
		if result.Error != "" {
			return fmt.Errorf("%s", result.Error)
		}
		return nil
	}
	if err := handoff(service.record, nil, stop); err != nil {
		return err
	}
	return process.Wait()
}

func serveMntExport(request *mntExportRequest) error {
	if request == nil || request.Peer.Kind != "mount" {
		return fmt.Errorf("invalid mount export request")
	}
	if err := validateRemoteTask(request.Peer); err != nil {
		return err
	}
	if err := mnt.ValidateName(request.Hostname); err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer cancel()
	mux, err := sshio.NewStreamMux(agentStdio(), false)
	if err != nil {
		return err
	}
	defer mux.Close()
	control, err := mux.AcceptStream()
	if err != nil {
		return err
	}
	defer control.Close()
	data, err := mux.AcceptStream()
	if err != nil {
		return err
	}
	defer data.Close()

	started := false
	err = mountExportStream(ctx, request, control, data, &started)
	if err != nil && !started {
		_ = writeControlJSON(control, resourceStartup{Error: err.Error()})
	}
	return err
}

// The child owns the mount and its directory. Closing its input requests
// unmount even while it is blocked waiting for a remote file operation.
func mountExportStream(ctx context.Context, request *mntExportRequest, control, data sshio.Stream, started *bool) error {
	worker, err := nativeWorkerPath("ssho-mount")
	if err != nil {
		return err
	}
	args := []string{"--stdio", request.Hostname}
	if request.ReadOnly {
		args = append(args, "--read-only")
	}
	if request.Stats {
		args = append(args, "--stats")
	}
	cmd := exec.Command(worker, args...)
	sys.DetachWorker(cmd)
	cmd.Stdout = data
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer input.Close()
	diagnostics, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	defer diagnostics.Close()
	if err := cmd.Start(); err != nil {
		return err
	}
	stop := func() { _ = input.Close() }
	defer context.AfterFunc(ctx, stop)()
	go func() {
		defer stop()
		_, _ = io.Copy(input, data)
	}()
	kill := make(chan struct{})
	go func() {
		defer stop()
		var action string
		if readControlJSON(control, &action) == nil && action == "kill" {
			close(kill)
		}
	}()

	reader := bufio.NewReader(diagnostics)
	line, _ := reader.ReadString('\n')
	point, ready := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "ready ")
	if !ready || point == "" {
		stop()
		_, _ = io.Copy(os.Stderr, reader)
		_ = cmd.Wait()
		return fmt.Errorf("native mount failed before readiness: %s", strings.TrimSpace(line))
	}
	release := beginIncomingTask(request.Peer, stop)
	defer release()
	*started = true
	startup := resourceStartup{ResourceRecord: ResourceRecord{Mountpoint: point}}
	if err := writeControlJSON(control, startup); err != nil {
		stop()
		_, _ = io.Copy(os.Stderr, reader)
		_ = cmd.Wait()
		return err
	}
	_, _ = io.Copy(os.Stderr, reader)
	err = cmd.Wait()
	select {
	case <-kill:
		var reply resourceReply
		if err != nil {
			reply.Error = err.Error()
		}
		if sendErr := writeControlJSON(control, reply); sendErr != nil {
			return sendErr
		}
	default:
	}
	return err
}
