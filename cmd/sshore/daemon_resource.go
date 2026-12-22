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

func runDaemonResource(c net.Conn, request localDaemonRequest, tasks *daemonTasks) (result error) {
	enc := jsontext.NewEncoder(c)
	var writeMu sync.Mutex
	write := func(value any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return json.MarshalEncode(enc, value)
	}
	defer func() {
		if result != nil {
			logutil.WithID(tasks.log, request.Resource.UID.String()).Error(fmt.Sprintf("%s request failed", request.Resource.kind()), "error", result)
			_ = write(resourceStartup{Type: "error", Error: result.Error()})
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
	stopDeadline := context.AfterFunc(ctx, func() { _ = c.SetReadDeadline(time.Now()) })
	defer stopDeadline()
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
	promptReplies := make(chan resourceStartupReply, 1)
	commits := make(chan error, 1)
	go func() {
		dec := jsontext.NewDecoder(c)
		for {
			var reply resourceStartupReply
			if err := json.UnmarshalDecode(dec, &reply); err != nil {
				select {
				case commits <- err:
				default:
				}
				cancel()
				return
			}
			switch reply.Type {
			case "prompt-reply":
				select {
				case promptReplies <- reply:
				case <-ctx.Done():
					return
				}
			case "commit":
				commits <- nil
				return
			default:
				select {
				case commits <- fmt.Errorf("invalid resource startup reply"):
				default:
				}
				cancel()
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
		case reply := <-promptReplies:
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
	handoff := func(record ResourceRecord, mount *registeredMount, stop resourceStop) error {
		return tasks.handoffResource(ctx, c, write, task, record, mount, commits, stop)
	}
	if config.Tunnel != nil {
		return runReverseTun(ctx, request, log, handoff, prompt)
	}
	return tasks.runNativeMount(ctx, request, log, handoff, prompt)
}

func (s *daemonTasks) handoffResource(ctx context.Context, c net.Conn, write func(any) error, task *daemonResourceTask, ready ResourceRecord, mount *registeredMount, ack <-chan error, stop resourceStop) error {
	task.mu.Lock()
	task.record.Detail, task.record.Remote, task.record.Mountpoint = ready.Detail, ready.Remote, ready.Mountpoint
	task.record.RemoteHome = ready.RemoteHome
	task.record.PeerHostname = ready.PeerHostname
	task.record.HostIP = ready.HostIP
	task.record.WindowsPaths = ready.WindowsPaths
	record := task.record
	task.mu.Unlock()
	if err := write(resourceStartup{Type: "ready", ResourceRecord: record}); err != nil {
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
	_ = write(resourceCommitReply{Started: true})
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
