package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
)

// The account exec and each daemon stream have independent native workers.
// Their lifetime belongs to the attachment, not the short dial context.
type wslStream struct {
	ctx          context.Context
	path, distro string
	diagnostic   io.Writer
	in           io.WriteCloser
	out          io.ReadCloser
	wait         func() error
	cancel       context.CancelFunc
}

func startWSLShellService(ctx context.Context, distro string, req remoteServiceRequest, diagnostic io.Writer) (*wslStream, error) {
	path, err := nativeWorkerPath("ssho-pty")
	if err != nil {
		return nil, err
	}
	stream, err := launchWSLStream(ctx, path, distro, diagnostic, "--account")
	if err != nil {
		return nil, err
	}
	timer := time.AfterFunc(requestTimeout, stream.cancel)
	_, err = exchangeRemoteService(stream, req)
	if !timer.Stop() && err == nil {
		err = context.DeadlineExceeded
	}
	if err != nil {
		stream.Close()
		return nil, err
	}
	return stream, nil
}

func launchWSLStream(ctx context.Context, path, distro string, diagnostic io.Writer, args ...string) (*wslStream, error) {
	child, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(child, path, append([]string{"--wsl", distro}, args...)...)
	cmd.Stderr = diagnostic
	cmd.WaitDelay = 2 * time.Second
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		in.Close()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	return &wslStream{ctx, path, distro, diagnostic, in, out, sync.OnceValue(cmd.Wait), cancel}, nil
}

func (s *wslStream) DialTCP(ctx context.Context, address string) (net.Conn, error) {
	addr, err := netip.ParseAddrPort(address)
	if err != nil || addr.Addr() != netip.MustParseAddr("127.0.0.1") || addr.Port() == 0 {
		return nil, fmt.Errorf("invalid WSL daemon address %q", address)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return launchWSLStream(s.ctx, s.path, s.distro, s.diagnostic, "--account-port", strconv.Itoa(int(addr.Port())))
}

func (s *wslStream) Destination() sshio.Destination { return sshio.Destination{Host: s.distro} }
func (s *wslStream) Read(b []byte) (int, error)     { return s.out.Read(b) }
func (s *wslStream) Write(b []byte) (int, error)    { return s.in.Write(b) }
func (s *wslStream) CloseWrite() error              { return s.in.Close() }
func (s *wslStream) Wait() error                    { return s.wait() }
func (s *wslStream) Close() error {
	s.cancel()
	s.in.Close()
	s.out.Close()
	return s.wait()
}
func (s *wslStream) CloseAndWait() error            { return s.Close() }
func (s *wslStream) LocalAddr() net.Addr            { return &net.UnixAddr{Name: "ssho-pty", Net: "pipe"} }
func (s *wslStream) RemoteAddr() net.Addr           { return &net.UnixAddr{Name: s.distro, Net: "vsock"} }
func (*wslStream) SetDeadline(time.Time) error      { return os.ErrNoDeadline }
func (*wslStream) SetReadDeadline(time.Time) error  { return os.ErrNoDeadline }
func (*wslStream) SetWriteDeadline(time.Time) error { return os.ErrNoDeadline }
