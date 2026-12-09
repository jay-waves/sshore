package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/jay-waves/sshore/internal/mnt"
	"github.com/jay-waves/sshore/internal/mnt/sftp"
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
		Operations: offer.Operations}
	if connection.Instance == 0 || request.PID <= 0 {
		return requestRecord{}, fmt.Errorf("invalid source shell identity")
	}
	if err := validateRecentConnection(connection); err != nil {
		return requestRecord{}, err
	}
	err = prepareApprovalDirectory(&request)
	return request, err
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
	var started ResourceRecord
	err := termui.RunLocalConsole(func(*termui.LocalConsole) error {
		var launch func(context.Context) (ResourceRecord, error)
		// Release stdin before the SSH broker reads credentials in this console.
		err := termui.WithLocalInput(ctx, func(input *termui.Input) error {
			termui.WriteConsoleBody(os.Stdout, approvalDescription(request))
			var err error
			launch, err = reviewResourceAction(input, &request)
			decision := "not granted"
			if err == nil {
				decision = "granted"
			}
			auditClient(slog.LevelInfo, "approval", map[string]any{
				"op": request.Operations[0].Kind, "decision": decision, "id": request.Connection.Instance.String(),
			})
			return err
		})
		if err != nil {
			return err
		}
		started, err = launch(ctx)
		return err
	})
	if started.UID != 0 {
		reportResourceStartup(started)
	}
	return err
}

func reviewResourceAction(input *termui.Input, request *requestRecord) (func(context.Context) (ResourceRecord, error), error) {
	var mount ftpOptions
	var err error
	switch request.Operations[0].Kind {
	case "mount":
		mount, err = selectApprovedMount(input, request)
	case "mount-reverse":
		mount, err = selectApprovedReverseMount(input, request)
	case "tunnel":
		tunnel, err := selectApprovedTunnel(input, request)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context) (ResourceRecord, error) {
			return launchResourceBackground(ctx, resourceConfig{Tunnel: &tunnel}, tunnel.Connection.Directory)
		}, nil
	default:
		return nil, fmt.Errorf("unsupported approval operation")
	}
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) (ResourceRecord, error) {
		return launchMount(ctx, mount)
	}, nil
}

func approvalDescription(request requestRecord) string {
	var body strings.Builder
	fmt.Fprintf(&body, "From %s / %s\n", cleanText(request.Connection.Host), cleanText(request.Connection.Session))
	op := request.Operations[0]
	if op.Kind == "tunnel" {
		fmt.Fprintf(&body, "\nAllow remote %s connections to this machine at %s", strings.ToUpper(cleanText(op.Protocol)), cleanText(op.VirtualIP))
		return body.String()
	}
	if op.Kind == "mount-reverse" {
		fmt.Fprint(&body, "\nExport this client's home directory to the remote host")
		return body.String()
	}
	mode := "read-write"
	if op.ReadOnly {
		mode = "read-only"
	}
	fmt.Fprintf(&body, "\nMount remote directory %s (%s)", cleanText(op.Path), mode)
	if op.LocalHint != "" {
		fmt.Fprintf(&body, "\nSuggested local endpoint: %s", cleanText(op.LocalHint))
	}
	return body.String()
}

func selectApprovedTunnel(input *termui.Input, r *requestRecord) (tunConfig, error) {
	op := r.Operations[0]
	line, err := input.Read("Allow remote connections? [y/N]: ", false)
	if err != nil {
		return tunConfig{}, fmt.Errorf("approval cancelled: %w", err)
	}
	if !termui.ConfirmYes(line) {
		return tunConfig{}, fmt.Errorf("approval declined")
	}
	return tunConfig{
		Host: r.Connection.Host, Name: op.Name,
		Protocol: op.Protocol, Reverse: true, VirtualIP: op.VirtualIP, WorkerID: op.WorkerID,
		Connection: &r.Connection, ApprovalID: r.ID, ResumePID: r.PID,
	}, nil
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

func selectApprovedMount(input *termui.Input, r *requestRecord) (ftpOptions, error) {
	op := r.Operations[0]
	hint, err := approvalPathHint(op.LocalHint)
	if err != nil {
		return ftpOptions{}, err
	}
	if err := sftp.CheckPlatform(); err != nil {
		return ftpOptions{}, err
	}
	mountpoint, err := readReviewPath(input, "Mountpoint (Enter to approve, blank for auto-assign, Ctrl-C to cancel): ", hint, true,
		func(path string) (string, error) { return mnt.ResolveMountpoint(path, sftp.ValidateMountpoint) })
	if err != nil {
		return ftpOptions{}, err
	}
	return ftpOptions{
		Host: r.Connection.Host, Remote: op.Path, Mountpoint: mountpoint, ReadOnly: op.ReadOnly, Name: op.Name,
		IOTimeoutNanos: defaultMountIOTimeout.Nanoseconds(),
		ApprovalID:     r.ID, ResumePID: r.PID, Connection: &r.Connection,
	}, nil
}

func selectApprovedReverseMount(input *termui.Input, r *requestRecord) (ftpOptions, error) {
	op := r.Operations[0]
	line, err := input.Read("Export this client's home directory? [y/N]: ", false)
	if err != nil {
		return ftpOptions{}, fmt.Errorf("approval cancelled: %w", err)
	}
	if !termui.ConfirmYes(line) {
		return ftpOptions{}, fmt.Errorf("approval declined")
	}
	hostname := localHostname()
	if hostname == "" || strings.ContainsAny(hostname, "/\\\x00\r\n") {
		return ftpOptions{}, fmt.Errorf("cannot determine this client's hostname")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ftpOptions{}, err
	}
	home, err = sys.Abs(home)
	if err != nil {
		return ftpOptions{}, err
	}
	return ftpOptions{Host: r.Connection.Host, SSH: r.Connection.SSH, SSHDirectory: r.Connection.Directory,
		Remote: "/", Mountpoint: "~/n/" + hostname, LocalSource: home,
		Name: op.Name, ExcludeMountTree: true,
		IOTimeoutNanos: defaultMountIOTimeout.Nanoseconds()}, nil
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
