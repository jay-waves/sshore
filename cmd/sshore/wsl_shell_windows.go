//go:build windows

package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"

	transportio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/wsl"
)

func registeredWSL(host string) bool {
	if host == "" {
		return false
	}
	ok, _ := wsl.IsRegistered(host)
	return ok
}

func openWSLShellTransport(ctx context.Context, o *options, transports clientTransports) (net.Conn, error) {
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopSetup := context.AfterFunc(ctx, cancel)
	defer stopSetup()
	pipes, hostname, err := startWSLService(lifetime, o.wslDistribution, shellServiceRequest(o))
	if err != nil {
		cancel()
		return nil, err
	}
	context.AfterFunc(lifetime, func() { _ = pipes.CloseAndWait() })
	return attachGuestShell(ctx, o, transports, pipes, transportio.Destination{Host: o.wslDistribution}, hostname, nil, lifetime, cancel)
}

func startWSLService(ctx context.Context, distro string, req remoteServiceRequest) (*wsl.Transport, string, error) {
	debugf("launching WSL service: distribution=%s operation=%s", distro, req.Operation)
	command := remoteServiceSSHCommand
	multiplex := req.Operation == "shell"
	if multiplex {
		command += " " + wslAgentMode
	}
	startup, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req.Release = version
	var hello hostInfo
	var exchangeErr error
	transport, err := wsl.StartTransport(startup, distro, command, multiplex, os.Stderr, func(stream io.ReadWriter) error {
		hello, exchangeErr = exchangeRemoteService(stream, req)
		return exchangeErr
	})
	if err != nil {
		if exchangeErr != nil && startup.Err() == nil {
			return nil, "", exchangeErr
		}
		return nil, "", fmt.Errorf("%w: %w", errRemoteServiceUnavailable, err)
	}
	return transport, hello.Hostname, nil
}

func startWSLHostService(ctx context.Context, distro string, req remoteServiceRequest) (hostServiceStream, error) {
	stream, _, err := startWSLService(ctx, distro, req)
	return stream, err
}
