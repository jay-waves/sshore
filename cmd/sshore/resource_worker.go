package main

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

// Only worker-to-daemon startup traffic uses this envelope. The CLI receives
// the path-selection payload or the daemon's own ready and commit replies.
type workerStartupEvent struct {
	Type string `json:"type"`
	resourceStartup
}

const (
	workerPaths   = "paths"
	workerStartup = "startup"
)

func resourceWorkerReader(r io.Reader) func(any) error {
	// The daemon encodes one JSON record per line. Bound each record so a
	// long-lived control stream never exhausts a cumulative input budget.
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

func runResourceWorkerCommand(kind string) (code int, resultErr error) {
	read := resourceWorkerReader(os.Stdin)
	enc := jsontext.NewEncoder(os.Stdout)
	ready := false
	defer func() {
		if !ready && resultErr != nil {
			_ = json.MarshalEncode(enc, workerStartupEvent{workerStartup, resourceStartup{Error: cleanText(resultErr.Error())}})
		}
	}()
	var config resourceConfig
	if err := read(&config); err != nil {
		return 1, err
	}
	if config.kind() != kind || !validTaskUID(config.UID) {
		return 1, fmt.Errorf("%s worker requires a registered %s configuration", kind, kind)
	}
	publish := func(record resourceRecord) error {
		err := json.MarshalEncode(enc, workerStartupEvent{workerStartup, resourceStartup{resourceRecord: record}})
		ready = err == nil
		return err
	}
	// Once configured, both worker kinds shut down on SIGTERM or loss of
	// their daemon control pipe. Before configuration the default signal
	// action can terminate a worker blocked waiting for its first frame.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	if kind == "mount" {
		resultErr = runMountWorker(ctx, config, read, enc, publish)
	} else {
		resultErr = runForwardWorker(ctx, config, read, publish)
	}
	if !ready && resultErr == nil {
		resultErr = errors.New("resource worker stopped before readiness")
	}
	if resultErr != nil {
		return 1, resultErr
	}
	return 0, nil
}
