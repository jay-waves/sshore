//go:build windows

package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"

	"github.com/xtaci/smux"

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
	mode := "new"
	name := o.session
	if o.command == "attach" {
		mode = "attach"
		if o.instance != 0 {
			name = o.instance.String()
		}
	}
	req := remoteServiceRequest{Operation: "shell", Mode: mode, Name: name, Instance: o.instance, Directory: o.startupDirectory}
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopSetup := context.AfterFunc(ctx, cancel)
	defer stopSetup()
	pipes, hostname, err := startWSLService(lifetime, o.wslDistribution, req)
	if err != nil {
		cancel()
		return nil, err
	}
	context.AfterFunc(lifetime, func() { _ = pipes.mux.Close() })
	return attachGuestShell(ctx, o, transports, pipes, hostname, nil, lifetime, cancel)
}

func startWSLService(ctx context.Context, distro string, req remoteServiceRequest) (*wslCarrier, string, error) {
	debugf("launching WSL service: distribution=%s operation=%s", distro, req.Operation)
	command := remoteServiceSSHCommand
	if req.Operation == "shell" {
		command += " " + wslAgentMode
	}
	cmd, err := wsl.Start(distro, command)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", errRemoteServiceUnavailable, err)
	}
	pipe := &stdioPipe{ReadCloser: cmd.Stdout, WriteCloser: cmd.Stdin}
	carrier := &wslCarrier{ReadWriter: pipe, distro: distro, cmd: cmd}
	go func() { _, _ = io.Copy(os.Stderr, cmd.Stderr) }()
	startup, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	stop := context.AfterFunc(startup, func() { _ = pipe.Close() })
	defer stop()
	if req.Operation == "shell" {
		carrier.mux, err = smux.Client(pipe, wslMuxConfig())
		if err == nil {
			carrier.ReadWriter, err = carrier.mux.OpenStream()
		}
		if err != nil {
			_ = carrier.CloseAndWait()
			return nil, "", fmt.Errorf("%w: %w", errRemoteServiceUnavailable, err)
		}
	}
	req.Release = version
	hello, err := exchangeRemoteService(carrier, req)
	if err != nil || !stop() {
		_ = carrier.CloseAndWait()
		if err == nil {
			err = startup.Err()
		}
		return nil, "", err
	}
	return carrier, hello.Hostname, nil
}

func startWSLHostService(ctx context.Context, distro string, req remoteServiceRequest) (hostServiceStream, error) {
	stream, _, err := startWSLService(ctx, distro, req)
	return stream, err
}

type wslCarrier struct {
	io.ReadWriter
	distro string
	cmd    *wsl.Command
	mux    *smux.Session
}

func (w *wslCarrier) CloseAndWait() error {
	if w.mux != nil {
		_ = w.mux.Close()
	}
	return w.cmd.Close()
}

func (w *wslCarrier) Wait() error {
	_, err := w.cmd.Wait()
	return err
}
func (w *wslCarrier) Destination() transportio.Destination {
	return transportio.Destination{Host: w.distro}
}

func (w *wslCarrier) DialTCP(ctx context.Context, address string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validDaemonDataAddress(address) {
		return nil, fmt.Errorf("invalid WSL daemon endpoint")
	}
	// The agent already knows the endpoint from shell setup.
	return w.mux.OpenStream()
}
