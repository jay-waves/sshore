//go:build !windows

package main

import (
	"context"
	"errors"
	"net"

	"github.com/jay-waves/sshore/internal/wsl"
)

func registeredWSL(host string) bool {
	if host == "" {
		return false
	}
	ok, _ := wsl.IsRegistered(host)
	return ok
}

func openWSLShellTransport(context.Context, *options, clientTransports) (net.Conn, error) {
	return nil, errors.New("WSL is only available on Windows")
}

func startWSLHostService(context.Context, string, remoteServiceRequest) (hostServiceStream, error) {
	return nil, errors.New("WSL is only available on Windows")
}
