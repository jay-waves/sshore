package ssh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/wsl"
	cryptossh "golang.org/x/crypto/ssh"
)

// workerConn is the byte stream of an authenticated native worker launch.
// Closing the worker interrupts both pipes, including reads during key exchange.
type workerConn struct {
	io.Reader
	io.Writer
	close func() error
}

func (c *workerConn) Close() error                   { return c.close() }
func (*workerConn) LocalAddr() net.Addr              { return &net.UnixAddr{Name: "ssho", Net: "pipe"} }
func (*workerConn) RemoteAddr() net.Addr             { return &net.UnixAddr{Name: "ssho-pty", Net: "pipe"} }
func (*workerConn) SetDeadline(time.Time) error      { return os.ErrNoDeadline }
func (*workerConn) SetReadDeadline(time.Time) error  { return os.ErrNoDeadline }
func (*workerConn) SetWriteDeadline(time.Time) error { return os.ErrNoDeadline }

// DialWSL uses the private VSOCK bootstrap to pin one-time SSH public keys.
// No keys are read from the user's SSH configuration or written to disk.
func DialWSL(ctx context.Context, distro, executable string, diagnostic io.Writer) (*Client, error) {
	conn, err := wsl.Dial(ctx, distro, executable+" dial --vsock", diagnostic)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	client, err := guestHandshake(conn, distro)
	if !stop() {
		err = ctx.Err()
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return client, nil
}

// WorkerPipe owns a child and exposes its inherited pipes as an SSH transport.
func WorkerPipe(cmd *exec.Cmd) (net.Conn, error) {
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	conn := &workerConn{Reader: out, Writer: in, close: sync.OnceValue(func() error {
		_ = cmd.Process.Kill()
		in.Close()
		out.Close()
		return cmd.Wait()
	})}
	return conn, nil
}

func guestHandshake(conn net.Conn, distro string) (*Client, error) {
	// Base64 of an SSH Ed25519 public key, matching the guest dial endpoint.
	var host [68]byte
	if _, err := io.ReadFull(conn, host[:]); err != nil {
		return nil, fmt.Errorf("read WSL host key: %w", err)
	}
	blob, err := base64.StdEncoding.DecodeString(string(host[:]))
	if err != nil {
		return nil, err
	}
	peer, err := cryptossh.ParsePublicKey(blob)
	if err != nil {
		return nil, err
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	signer, err := cryptossh.NewSignerFromKey(key)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(conn, base64.StdEncoding.EncodeToString(signer.PublicKey().Marshal())); err != nil {
		return nil, err
	}
	config := &cryptossh.ClientConfig{
		User: "ssho", HostKeyCallback: cryptossh.FixedHostKey(peer),
		Auth: []cryptossh.AuthMethod{cryptossh.PublicKeys(signer)},
	}
	raw, channels, requests, err := cryptossh.NewClientConn(conn, "ssho-dial:22", config)
	if err != nil {
		return nil, err
	}
	return &Client{transport: cryptossh.NewClient(raw, channels, requests), destination: Destination{Host: distro}}, nil
}
