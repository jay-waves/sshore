package main

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	"github.com/jay-waves/sshore/internal/sys"
)

func runDaemonResource(c net.Conn, request localDaemonRequest, tasks *daemonTasks) (result error) {
	enc := jsontext.NewEncoder(c)
	defer func() {
		if result != nil {
			logutil.WithID(tasks.log, request.Resource.UID.String()).Error(fmt.Sprintf("%s request failed", request.Resource.kind()), "error", result)
			_ = json.MarshalEncode(enc, resourceStartup{Error: result.Error()})
		}
	}()
	config := *request.Resource
	config.UID = 0
	config.AccountID = tasks.accountID
	record := config.record()
	if record.Kind == "" {
		return errors.New("invalid resource configuration")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	task, err := tasks.registerResource(record, cancel)
	if err != nil {
		return err
	}
	config.UID = task.record.UID
	request.Resource = &config
	defer tasks.finishResource(task)
	defer func() { _ = c.SetReadDeadline(time.Now()) }()
	switch {
	case config.Mount != nil:
		mount := *config.Mount
		mount.Name = task.taskName()
		config.Mount = &mount
	case config.Tunnel != nil:
		tunnel := *config.Tunnel
		tunnel.Name = task.taskName()
		config.Tunnel = &tunnel
	}
	log := newDiagnosticWriter(logutil.WithID(tasks.log, config.UID.String()), config.kind())
	defer log.Flush()
	if config.Tunnel != nil {
		return tasks.runTunnelTask(ctx, config, enc, c, log, request, task)
	}
	return tasks.superviseResourceWorker(ctx, config, enc, c, log, request, task)
}

func awaitResourceCommit(dec *jsontext.Decoder, abandon func()) <-chan error {
	ack := make(chan error, 1)
	go func() {
		var answer string
		err := json.UnmarshalDecode(dec, &answer)
		if err == nil && answer != "commit" {
			err = fmt.Errorf("invalid startup acknowledgement")
		}
		if err != nil {
			abandon()
		}
		ack <- err
	}()
	return ack
}

func (s *daemonTasks) handoffResource(ctx context.Context, c net.Conn, enc *jsontext.Encoder, task *daemonResourceTask, ready resourceRecord, mount *registeredMount, ack <-chan error, stop resourceStop) error {
	task.mu.Lock()
	task.record.Detail, task.record.Remote, task.record.Mountpoint = ready.Detail, ready.Remote, ready.Mountpoint
	task.record.RemoteHome = ready.RemoteHome
	task.record.PeerHostname = ready.PeerHostname
	task.record.HostIP = ready.HostIP
	task.record.WindowsPaths = ready.WindowsPaths
	record := task.record
	task.mu.Unlock()
	if err := json.MarshalEncode(enc, record); err != nil {
		return err
	}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case err := <-ack:
		if err != nil {
			return err
		}
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return fmt.Errorf("resource startup acknowledgement timed out")
	}
	task.stopMu.Lock()
	if ctx.Err() != nil {
		task.stopMu.Unlock()
		return fmt.Errorf("resource stopped during startup")
	}
	task.stop = stop
	task.mu.Lock()
	task.mount = mount
	task.mu.Unlock()
	task.stopMu.Unlock()

	logutil.WithID(s.log, record.UID.String()).Info(fmt.Sprintf("%s started", record.Kind))
	// The daemon owns the committed task even if the initiator loses its reply.
	_ = json.MarshalEncode(enc, resourceCommitReply{Started: true})
	_ = c.Close()
	return nil
}

const resourceWorkerExitGrace = 15 * time.Second

func (tasks *daemonTasks) superviseResourceWorker(ctx context.Context, config resourceConfig, enc *jsontext.Encoder, c net.Conn, log io.Writer, request localDaemonRequest, task *daemonResourceTask) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "daemon", config.kind())
	sys.DetachWorker(cmd)
	cmd.Dir = request.Directory
	cmd.Env = request.Env
	cmd.Stderr = log
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer input.Close()
	// Keep the read end independent of Cmd.Wait so a control request can
	// consume the worker's final reply after it exits.
	output, childOutput, err := os.Pipe()
	if err != nil {
		return err
	}
	defer output.Close()
	defer childOutput.Close()
	cmd.Stdout = childOutput
	childInput := jsontext.NewEncoder(input)
	child := jsontext.NewDecoder(output)
	owner, releaseWorker := context.WithCancel(ctx)
	defer releaseWorker()
	if err = cmd.Start(); err != nil {
		return err
	}
	childOutput.Close()
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
		releaseWorker()
	}()
	killWorker := func() {
		_ = cmd.Process.Kill()
		_ = input.Close()
		_ = output.Close()
	}
	context.AfterFunc(owner, func() {
		input.Close()
		timer := time.NewTimer(resourceWorkerExitGrace)
		defer timer.Stop()
		select {
		case <-exited:
		case <-timer.C:
			killWorker()
		}
	})
	var control sync.Mutex
	defer func() {
		releaseWorker()
		<-exited
		// The worker has exited. Let any control call consume its final reply
		// before closing the read end.
		control.Lock()
		output.Close()
		control.Unlock()
	}()
	// Watch the initiator before writing to the worker, so cancellation also
	// interrupts a blocked configuration write.
	dec := jsontext.NewDecoder(io.LimitReader(c, daemonBodyLimit))
	commit := awaitResourceCommit(dec, releaseWorker)
	if err = json.MarshalEncode(childInput, config); err != nil {
		return err
	}
	var startup resourceStartup
	if err := json.UnmarshalDecode(child, &startup); err != nil {
		return err
	}
	if startup.Error != "" {
		return json.MarshalEncode(enc, startup)
	}
	if startup.UID != config.UID {
		return errors.New("invalid worker readiness reply")
	}
	ready := startup.resourceRecord
	var mount *registeredMount
	if config.Mount != nil && startup.Mount != nil {
		mount = newRegisteredMount(owner, *config.Mount, request.Directory, *startup.Mount)
	}
	stop := func(mode resourceStopMode) (bool, error) {
		action := "kill"
		if mode == resourceSuspend && config.Mount != nil && config.Mount.LiveOn {
			action = "suspend"
		}
		control.Lock()
		defer control.Unlock()
		// A hung worker cannot keep daemon task control blocked on its pipe.
		timer := time.AfterFunc(resourceStopTimeout, killWorker)
		defer timer.Stop()
		if err := json.MarshalEncode(childInput, action); err != nil {
			return false, err
		}
		var reply resourceReply
		if err := json.UnmarshalDecode(child, &reply); err != nil {
			return false, fmt.Errorf("resource worker stopped without a stop result: %w", err)
		}
		if reply.Error != "" {
			return false, errors.New(reply.Error)
		}
		if action == "kill" {
			releaseWorker()
		}
		return action == "suspend", nil
	}
	if err = tasks.handoffResource(owner, c, enc, task, ready, mount, commit, stop); err != nil {
		return err
	}
	<-exited
	return nil
}

// diagnosticWriter turns diagnostic output into individually identifiable log lines.
type diagnosticWriter struct {
	mu      sync.Mutex
	log     *slog.Logger
	pending string
	kind    string
}

func newDiagnosticWriter(log *slog.Logger, kind string) *diagnosticWriter {
	return &diagnosticWriter{log: log, kind: kind}
}

func (s *diagnosticWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending += string(p)
	for {
		line, rest, ok := strings.Cut(s.pending, "\n")
		if !ok {
			break
		}
		s.log.Warn(fmt.Sprintf("%s: %s", s.kind, cleanText(line)))
		s.pending = rest
	}
	return len(p), nil
}

func (s *diagnosticWriter) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending != "" {
		s.log.Warn(fmt.Sprintf("%s: %s", s.kind, cleanText(s.pending)))
		s.pending = ""
	}
}

func resourceWorkerReader(r io.Reader) func(any) error {
	// Bound each JSON control frame independently on the long-lived worker pipe.
	input := bufio.NewScanner(r)
	input.Buffer(nil, daemonBodyLimit)
	return func(value any) error {
		if input.Scan() {
			return json.Unmarshal(input.Bytes(), value)
		}
		if err := input.Err(); err != nil {
			return err
		}
		return io.EOF
	}
}

func runMountWorkerCommand() (code int, resultErr error) {
	read := resourceWorkerReader(os.Stdin)
	enc := jsontext.NewEncoder(os.Stdout)
	ready := false
	defer func() {
		if !ready && resultErr != nil {
			_ = json.MarshalEncode(enc, resourceStartup{Error: cleanText(resultErr.Error())})
		}
	}()
	var config resourceConfig
	if err := read(&config); err != nil {
		return 1, err
	}
	if config.kind() != "mount" || config.UID == 0 {
		return 1, errors.New("mount worker requires a registered mount configuration")
	}
	publish := func(startup resourceStartup) error {
		err := json.MarshalEncode(enc, startup)
		ready = err == nil
		return err
	}
	// After configuration, turn TERM into worker cancellation.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	resultErr = runMountWorker(ctx, config, read, enc, publish)
	if !ready && resultErr == nil {
		resultErr = errors.New("resource worker stopped before readiness")
	}
	if resultErr != nil {
		return 1, resultErr
	}
	return 0, nil
}
