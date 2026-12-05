package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/jay-waves/sshore/internal/files/mountfs"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/termui"
)

func newApprovalRequest(o options, shellPID int, offer *message) (requestRecord, error) {
	if err := validateOperations(offer.Operations); err != nil {
		return requestRecord{}, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return requestRecord{}, err
	}
	connection, err := connectionFromOptions(o)
	if err != nil {
		return requestRecord{}, err
	}
	request := requestRecord{Connection: connection, PID: shellPID, ID: offer.ApprovalID, Directory: cwd,
		Operations: offer.Operations, transport: o.reusable}
	if connection.Instance == 0 || request.PID <= 0 {
		return requestRecord{}, fmt.Errorf("invalid source shell identity")
	}
	if err := validateRecentConnection(connection); err != nil {
		return requestRecord{}, err
	}
	err = prepareApprovalDirectory(&request)
	return request, err
}

type approvedOperation struct {
	configs []resourceConfig
}

func selectApprovedOperation(input *termui.Input, request requestRecord) (approvedOperation, error) {
	var selected approvedOperation
	var err error
	kind := request.Operations[0].Kind
	if len(request.Operations) > 1 {
		line, err := input.ReadPrefilled("Approve this request? [y/N] ", false, "")
		if err != nil || !termui.ConfirmYes(line) {
			return selected, errors.New("approval cancelled")
		}
	}
	switch kind {
	case "mount", "forward":
		for _, op := range request.Operations {
			config, err := selectApprovedResource(input, &request, op)
			if err != nil {
				return selected, err
			}
			selected.configs = append(selected.configs, config)
		}
	}
	return selected, err
}

type localApproval struct {
	request *requestRecord
	source  options
}

func executeLocalApproval(request *requestRecord) error {
	ctx, stop := signal.NotifyContext(request.scope, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return reviewLocalOperations(ctx, *request)
}

func reviewLocalOperations(ctx context.Context, request requestRecord) error {
	var selection approvedOperation
	var started []resourceRecord
	err := termui.RunLocalConsole(func(*termui.LocalConsole) error {
		// Release stdin before the SSH broker reads credentials in this console.
		err := termui.WithLocalInput(ctx, func(input *termui.Input) error {
			termui.WriteConsoleBody(os.Stdout, approvalDescription(request))
			var err error
			selection, err = selectApprovedOperation(input, request)
			decision := "not granted"
			if err == nil {
				decision = "granted"
			}
			auditClient(slog.LevelInfo, "approval", map[string]any{
				"op": request.Operations[0].Kind, "decision": decision,
				"id": request.Connection.Instance.String(),
			})
			return err
		})
		if err != nil {
			return err
		}
		return startResources(ctx, selection.configs, func(record resourceRecord) { started = append(started, record) })
	})
	for _, record := range started {
		reportResourceStartup(record)
	}
	return err
}

func approvalDescription(request requestRecord) string {
	var body strings.Builder
	fmt.Fprintf(&body, "From %s / %s\n", cleanText(request.Connection.Host), cleanText(request.Connection.Session))
	for _, op := range request.Operations {
		switch op.Kind {
		case "mount":
			mode := "read-write"
			if op.ReadOnly {
				mode = "read-only"
			}
			fmt.Fprintf(&body, "\nMount remote directory %s (%s)", cleanText(op.Path), mode)
		case "forward":
			if len(request.Operations) > 1 {
				f := forwardConfig{Rule: op.Forward}
				fmt.Fprintf(&body, "\n%s", f.description(originHostKey, request.Connection.Host))
			} else {
				fmt.Fprintf(&body, "\n%s", pendingForwardDescription(op.Forward))
			}
			continue
		}
		if op.LocalHint != "" {
			fmt.Fprintf(&body, "\nSuggested local endpoint: %s", cleanText(op.LocalHint))
		}
	}
	return body.String()
}

func prepareApprovalDirectory(r *requestRecord) error {
	if r.Connection.Directory == "" {
		r.Connection.Directory = r.Directory
	}
	for parent := r.Connection.Parent; parent != nil; parent = parent.Parent {
		if !parent.Hosted && parent.Directory == "" {
			parent.Directory = r.Connection.Directory
		}
	}
	info, err := os.Stat(r.Connection.Directory)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("SSH working directory is no longer a directory")
	}
	return nil
}

func selectApprovedResource(input *termui.Input, r *requestRecord, op operation) (resourceConfig, error) {
	if op.Kind == "mount" {
		hint, err := approvalPathHint(op.LocalHint)
		if err != nil {
			return resourceConfig{}, err
		}
		if err := mountfs.CheckPlatform(); err != nil {
			return resourceConfig{}, err
		}
		mountpoint, err := readMountApprovalPath(input, hint)
		if err != nil {
			return resourceConfig{}, err
		}
		return resourceConfig{Mount: &ftpOptions{
			Host: r.Connection.Host, Remote: op.Path, Mountpoint: mountpoint, ReadOnly: op.ReadOnly,
			IOTimeoutNanos: defaultMountIOTimeout.Nanoseconds(),
			ApprovalID:     r.ID, ResumePID: r.PID, Connection: &r.Connection,
		}}, nil
	}

	rule := op.Forward
	if len(r.Operations) == 1 {
		port, err := readForwardPort(input, rule)
		if err != nil {
			return resourceConfig{}, err
		}
		rule.LocalPort = port
	}
	f := forwardConfig{
		Host: r.Connection.Host, Rule: rule,
		ResumePID: r.PID, ApprovalID: r.ID, Connection: &r.Connection,
	}
	return resourceConfig{Forward: &f}, nil
}

func approvalPathHint(hint string) (string, error) {
	if hint == "" {
		return "", nil
	}
	path, err := sys.ExpandHome(hint)
	if err != nil {
		return "", fmt.Errorf("invalid local path suggestion: %w", err)
	}
	return path, nil
}
