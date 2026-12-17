package main

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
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
	if config.Tunnel != nil && !config.Tunnel.Reverse {
		return errors.New("only reverse tunnels run in the daemon")
	}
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
	log := newDiagnosticWriter(logutil.WithID(tasks.log, config.UID.String()), config.kind())
	defer log.Flush()
	commit := awaitResourceCommit(jsontext.NewDecoder(c), cancel)
	handoff := func(record ResourceRecord, mount *registeredMount, stop resourceStop) error {
		return tasks.handoffResource(ctx, c, enc, task, record, mount, commit, stop)
	}
	if config.Tunnel != nil {
		return runReverseTun(ctx, request, log, handoff)
	}
	if config.Mount.LocalSource != "" {
		service := &resourceService{record: config.record(), accountID: config.AccountID, auth: config.Auth, log: log, directory: request.Directory}
		return runMntExport(ctx, *config.Mount, service, handoff)
	}
	return tasks.runNativeMount(ctx, request, log, handoff)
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

func (s *daemonTasks) handoffResource(ctx context.Context, c net.Conn, enc *jsontext.Encoder, task *daemonResourceTask, ready ResourceRecord, mount *registeredMount, ack <-chan error, stop resourceStop) error {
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
