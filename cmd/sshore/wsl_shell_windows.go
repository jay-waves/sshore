//go:build windows

package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sync"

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
	context.AfterFunc(lifetime, func() { _ = pipes.Close() })
	shell := &wslShell{Command: pipes, lifetime: lifetime, distro: o.wslDistribution}
	return attachGuestShell(ctx, o, transports, shell, transportio.Destination{Host: o.wslDistribution}, hostname, nil, lifetime, cancel)
}

func startWSLService(ctx context.Context, distro string, req remoteServiceRequest) (*wsl.Command, string, error) {
	debugf("launching WSL service: distribution=%s operation=%s", distro, req.Operation)
	startup, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	process, err := wsl.StartService(distro, remoteServiceSSHCommand, os.Stderr)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", errRemoteServiceUnavailable, err)
	}
	stop := context.AfterFunc(startup, func() { _ = process.Close() })
	hello, err := exchangeRemoteService(process, req)
	if !stop() {
		err = startup.Err()
	}
	if err != nil {
		_ = process.Close()
		return nil, "", err
	}
	return process, hello.Hostname, nil
}

func startWSLHostService(ctx context.Context, distro string, req remoteServiceRequest) (hostServiceStream, error) {
	stream, _, err := startWSLService(ctx, distro, req)
	return stream, err
}

// The guest service exits after setup. Keep the native data path alive across
// owner, attachment and subsequent same-host shell switches.
type wslShell struct {
	*wsl.Command
	lifetime context.Context
	distro   string
	once     sync.Once
	bridge   *wsl.Bridge
	err      error
}

func (s *wslShell) DialTCP(ctx context.Context, address string) (net.Conn, error) {
	s.once.Do(func() {
		// remoteShellSetup has already validated the guest loopback endpoint.
		_, port, _ := net.SplitHostPort(address)
		path, err := nativeWorkerPath("ssho-capture")
		if err != nil {
			s.err = err
			return
		}
		cmd := exec.CommandContext(s.lifetime, path, "--wsl", s.distro, "--daemon-port", port)
		cmd.Stderr = os.Stderr
		s.bridge, s.err = wsl.StartBridge(s.lifetime, cmd)
	})
	if s.err != nil {
		return nil, s.err
	}
	return s.bridge.Dial(ctx)
}
