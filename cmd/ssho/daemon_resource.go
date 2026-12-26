package main

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
)

func runDaemonResource(c net.Conn, config resourceConfig, tasks *daemonTasks) (result error) {
	enc := jsontext.NewEncoder(c)
	var writeMu sync.Mutex
	write := func(value any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return json.MarshalEncode(enc, value)
	}
	defer func() {
		if result != nil {
			logutil.WithID(tasks.log, config.UID.String()).Error(fmt.Sprintf("%s request failed", config.kind()), "error", result)
			_ = write(resourceStartup{Type: "error", Error: result.Error()})
		}
	}()

	config.UID = 0
	if config.Tunnel != nil && !config.Tunnel.Reverse {
		return errors.New("only reverse tunnels run in the daemon")
	}
	config.AccountID = tasks.accountID
	record := config.resource()
	if record.Kind == "" {
		return errors.New("invalid resource configuration")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopDeadline := context.AfterFunc(ctx, func() { _ = c.SetReadDeadline(time.Now()) })
	defer stopDeadline()
	task, err := tasks.registerResource(record, cancel)
	if err != nil {
		return err
	}
	config.UID = task.record.UID

	defer tasks.finishResource(task)
	defer func() { _ = c.SetReadDeadline(time.Now()) }()
	log := newDiagnosticWriter(logutil.WithID(tasks.log, config.UID.String()), config.kind())
	defer log.Flush()
	replies := make(chan resourceStartupReply)
	go func() {
		dec := jsontext.NewDecoder(c)
		for {
			var reply resourceStartupReply
			if err := json.UnmarshalDecode(dec, &reply); err != nil {
				cancel()
				return
			}
			select {
			case replies <- reply:
			case <-ctx.Done():
				clear(reply.Secret)
				return
			}
			if reply.Type == "commit" {
				return
			}
		}
	}()
	prompt := func(promptCtx context.Context, text string) ([]byte, error) {
		if len(text) > maxSSHPrompt {
			return nil, fmt.Errorf("invalid SSH prompt")
		}
		if err := write(resourceStartup{Type: "prompt", Prompt: text}); err != nil {
			return nil, err
		}
		select {
		case reply := <-replies:
			if reply.Type != "prompt-reply" {
				clear(reply.Secret)
				return nil, errors.New("invalid prompt reply")
			}
			if reply.Error != "" {
				clear(reply.Secret)
				return nil, fmt.Errorf("SSH prompt failed: %s", reply.Error)
			}
			if len(reply.Secret) > maxSSHResponse {
				clear(reply.Secret)
				return nil, fmt.Errorf("invalid SSH secret response")
			}
			return reply.Secret, nil
		case <-promptCtx.Done():
			return nil, promptCtx.Err()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	handoff := func(record Resource, mount *registeredMount, stop resourceStop) error {
		return tasks.handoffResource(ctx, c, write, task, record, mount, replies, stop)
	}
	if config.Tunnel != nil {
		return runReverseTun(ctx, config, log, handoff, prompt)
	}
	return tasks.runNativeMount(ctx, config, log, handoff, prompt)
}

func (s *daemonTasks) handoffResource(ctx context.Context, c net.Conn, write func(any) error, task *daemonResourceTask, ready Resource, mount *registeredMount, ack <-chan resourceStartupReply, stop resourceStop) error {
	task.mu.Lock()
	task.record.Detail, task.record.Remote, task.record.Mountpoint = ready.Detail, ready.Remote, ready.Mountpoint
	task.record.RemoteHome = ready.RemoteHome
	task.record.PeerHostname = ready.PeerHostname
	task.record.HostIP = ready.HostIP
	task.record.WindowsPaths = ready.WindowsPaths
	record := task.record
	task.mu.Unlock()
	if err := write(resourceStartup{Type: "ready"}); err != nil {
		return err
	}
	select {
	case reply := <-ack:
		clear(reply.Secret)
		if reply.Type != "commit" {
			return errors.New("expected resource commit")
		}
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Second):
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
	_ = write(resourceStartup{Type: "started", Resource: record})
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
