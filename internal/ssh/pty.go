package ssh

import (
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// workerConn is the byte stream of an authenticated PTY worker launch.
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

// startWorkerPipe owns a child and exposes its inherited pipes as an SSH transport.
func startWorkerPipe(cmd *exec.Cmd) (net.Conn, error) {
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
		// Let the worker reap its children and remove task cgroups on EOF.
		in.Close()
		out.Close()
		timer := time.AfterFunc(5*time.Second, func() { _ = cmd.Process.Kill() })
		defer timer.Stop()
		return cmd.Wait()
	})}
	return conn, nil
}

// DialPTY starts a PTY worker and authenticates its inherited SSH pipes.
func DialPTY(path, keyDir string, env []string, stderr io.Writer) (*ssh.Client, error) {
	private, err := os.ReadFile(filepath.Join(keyDir, "ssho_client"))
	if err != nil {
		return nil, err
	}
	defer clear(private)
	signer, err := ssh.ParsePrivateKey(private)
	if err != nil {
		return nil, err
	}
	public, err := os.ReadFile(filepath.Join(keyDir, "ssho_host.pub"))
	if err != nil {
		return nil, err
	}
	host, _, _, _, err := ssh.ParseAuthorizedKey(public)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(path, "--stdio-ssh", "--host-key", filepath.Join(keyDir, "ssho_host"), "--authorized-key", filepath.Join(keyDir, "ssho_client.pub"))
	cmd.Env = env
	cmd.Stderr = stderr
	pipe, err := startWorkerPipe(cmd)
	if err != nil {
		return nil, err
	}
	timer := time.AfterFunc(25*time.Second, func() { pipe.Close() })
	defer timer.Stop()
	config := &ssh.ClientConfig{User: "ssho", HostKeyCallback: ssh.FixedHostKey(host), Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}}
	conn, channels, requests, err := ssh.NewClientConn(pipe, "ssho-pty:22", config)
	if err != nil {
		pipe.Close()
		return nil, err
	}
	return ssh.NewClient(conn, channels, requests), nil
}
