package main

import (
	"context"
	"fmt"
	"io"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/wsl"
)

func registeredWSL(host string) bool {
	if host == "" {
		return false
	}
	ok, _ := wsl.IsRegistered(host)
	return ok
}

func openAccountChannel(ctx context.Context, opts sshio.Options, diagnostic io.Writer) (*sshio.Process, error) {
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
	startup, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	client, err := sshio.DialWSL(startup, opts.Host, "ssho", diagnostic)
	if err != nil {
		return nil, fmt.Errorf("%w: WSL SSH: %w", errDialUnavailable, err)
	}
	return client, nil
}
