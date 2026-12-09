//go:build windows

package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"time"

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
	return attachGuestShell(ctx, o, transports, pipes, hostname, nil, lifetime, cancel)
}

func startWSLService(ctx context.Context, distro string, req remoteServiceRequest) (*wslCarrier, string, error) {
	debugf("launching WSL service: distribution=%s operation=%s", distro, req.Operation)
	cmd, err := wsl.Start(distro, remoteServiceSSHCommand)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", errRemoteServiceUnavailable, err)
	}
	carrier := &wslCarrier{distro: distro, cmd: cmd}
	go func() { _, _ = io.Copy(os.Stderr, cmd.Stderr) }()
	stop := context.AfterFunc(ctx, func() { _ = cmd.Kill() })
	defer stop()
	req.Release = version
	hello, err := exchangeRemoteService(carrier, req)
	if err != nil {
		_ = cmd.Close()
		return nil, "", err
	}
	return carrier, hello.Hostname, nil
}

func startWSLHostService(ctx context.Context, distro string, req remoteServiceRequest) (hostServiceStream, error) {
	stream, _, err := startWSLService(ctx, distro, req)
	return stream, err
}

type wslCarrier struct {
	distro string
	cmd    *wsl.Command
}

func (w *wslCarrier) Read(p []byte) (int, error)  { return w.cmd.Stdout.Read(p) }
func (w *wslCarrier) Write(p []byte) (int, error) { return w.cmd.Stdin.Write(p) }
func (w *wslCarrier) CloseAndWait() error         { return w.cmd.Close() }
func (w *wslCarrier) Wait() error {
	_, err := w.cmd.Wait()
	return err
}
func (w *wslCarrier) Destination() transportio.Destination {
	return transportio.Destination{Host: w.distro}
}

func (w *wslCarrier) DialTCP(ctx context.Context, address string) (net.Conn, error) {
	if err := guestDialTarget(address); err != nil {
		return nil, err
	}
	cmd, err := wsl.Start(w.distro, remoteServiceSSHCommand)
	if err != nil {
		return nil, err
	}
	go func() { _, _ = io.Copy(os.Stderr, cmd.Stderr) }()
	stop := context.AfterFunc(ctx, func() { _ = cmd.Kill() })
	conn := &wslPipe{cmd: cmd}
	_, err = exchangeRemoteService(conn, remoteServiceRequest{Release: version, Operation: "tcp-dial", Dial: address})
	stop()
	if err != nil || ctx.Err() != nil {
		_ = cmd.Close()
		if err == nil {
			err = ctx.Err()
		}
		return nil, err
	}
	return conn, nil
}

type wslPipe struct{ cmd *wsl.Command }

func (p *wslPipe) Read(b []byte) (int, error)  { return p.cmd.Stdout.Read(b) }
func (p *wslPipe) Write(b []byte) (int, error) { return p.cmd.Stdin.Write(b) }
func (p *wslPipe) Close() error                { return p.cmd.Close() }
func (p *wslPipe) LocalAddr() net.Addr         { return wslPipeAddr("wsl") }
func (p *wslPipe) RemoteAddr() net.Addr        { return wslPipeAddr("127.0.0.1") }
func (p *wslPipe) SetDeadline(t time.Time) error {
	return joinPipeErr(p.cmd.Stdout.SetDeadline(t), p.cmd.Stdin.SetDeadline(t))
}
func (p *wslPipe) SetReadDeadline(t time.Time) error  { return p.cmd.Stdout.SetDeadline(t) }
func (p *wslPipe) SetWriteDeadline(t time.Time) error { return p.cmd.Stdin.SetDeadline(t) }

func joinPipeErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

type wslPipeAddr string

func (a wslPipeAddr) Network() string { return "wsl" }
func (a wslPipeAddr) String() string  { return string(a) }
