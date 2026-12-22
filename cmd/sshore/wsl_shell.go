package main

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/wsl"
	legacy "github.com/jay-waves/sshore/pty/legacy/ssh"
)

func registeredWSL(host string) bool {
	if host == "" {
		return false
	}
	ok, _ := wsl.IsRegistered(host)
	return ok
}

func startAccountService(ctx context.Context, opts sshio.Options, diagnostic io.Writer) (*sshio.Process, error) {
	client, err := dialAccount(ctx, opts, diagnostic)
	if err != nil {
		return nil, err
	}
	return sshio.StartConnected(ctx, client, opts, diagnostic)
}

func dialAccount(ctx context.Context, opts sshio.Options, diagnostic io.Writer) (*sshio.Client, error) {
	if !registeredWSL(opts.Host) {
		return sshio.Dial(ctx, opts)
	}
	if len(opts.Args) != 0 {
		return nil, usage("WSL distributions do not accept SSH options")
	}
	path, err := nativeWorkerPath("ssho-pty")
	if err != nil {
		return nil, err
	}
	// The SSH client owns the worker after the dial deadline expires.
	cmd := exec.Command(path, "--wsl", opts.Host, "--service")
	cmd.Stderr = diagnostic
	cmd.WaitDelay = 2 * time.Second
	startup, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	client, err := legacy.DialWorker(startup, cmd, opts.Host)
	if err != nil {
		return nil, fmt.Errorf("%w: WSL SSH: %w", errRemoteServiceUnavailable, err)
	}
	return client, nil
}
