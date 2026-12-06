package main

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"os"
	"os/signal"
	"syscall"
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
	// Once configured, the mount worker shuts down on SIGTERM or loss of
	// their daemon control pipe. Before configuration the default signal
	// action can terminate a worker blocked waiting for its first frame.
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
