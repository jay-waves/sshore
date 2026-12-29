//go:build integration

package tests_test

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"encoding/binary"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"golang.org/x/crypto/ssh"
)

// Expose the worker's two inherited pipes as one SSH connection.
type fixturePipes struct {
	*os.File
	input io.WriteCloser
}

func (p fixturePipes) Write(b []byte) (int, error) { return p.input.Write(b) }
func (p fixturePipes) Close() error                { p.input.Close(); return p.File.Close() }
func (fixturePipes) LocalAddr() net.Addr           { return &net.UnixAddr{Name: "test", Net: "pipe"} }
func (fixturePipes) RemoteAddr() net.Addr          { return &net.UnixAddr{Name: "worker", Net: "pipe"} }

func testWorkerSSH(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	keys := t.TempDir()
	host := filepath.Join(keys, "host")
	client := filepath.Join(keys, "client.pub")
	private, err := mldsa.GenerateKey(mldsa.MLDSA65())
	check(err)
	block, err := sshio.MarshalIdentity(private, nil)
	check(err)
	check(os.WriteFile(host, block, 0600))
	setSSHFileMode(t, host, 0600)
	server, err := ssh.NewSignerFromKey(private)
	check(err)
	private, err = mldsa.GenerateKey(mldsa.MLDSA65())
	check(err)
	signer, err := ssh.NewSignerFromKey(private)
	check(err)
	check(os.WriteFile(client, ssh.MarshalAuthorizedKey(signer.PublicKey()), 0600))

	helper, err := os.Executable()
	check(err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	path := filepath.Join(filepath.Dir(os.Getenv("SSHO_TEST_WINDOWS_CLIENT")), "ssho-pty.exe")
	cmd := exec.CommandContext(ctx, path, "--stdio-ssh", "--host-key", host, "--authorized-key", client)
	cmd.Env = append(os.Environ(), "SHELL="+helper, "SSHO_TEST_GO_SHELL=1")
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	check(err)
	out, err := cmd.StdoutPipe()
	check(err)
	check(cmd.Start())
	defer func() { cancel(); cmd.Wait() }()
	conn, channels, requests, err := ssh.NewClientConn(fixturePipes{out.(*os.File), in}, "worker:22", &ssh.ClientConfig{
		User: "ssho", HostKeyCallback: ssh.FixedHostKey(server.PublicKey()), Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
	})
	check(err)
	peer := ssh.NewClient(conn, channels, requests)
	defer peer.Close()
	s, err := peer.NewSession()
	check(err)
	defer s.Close()
	check(s.Setenv("SSHO_INFO", "1"))
	check(s.RequestPty("xterm", 24, 80, nil))
	input, err := s.StdinPipe()
	check(err)
	reports, err := s.StderrPipe()
	check(err)
	var output bytes.Buffer
	s.Stdout = &output
	check(s.Shell())
	readInfo := func() []byte {
		var length uint16
		check(binary.Read(reports, binary.BigEndian, &length))
		data := make([]byte, length)
		_, err := io.ReadFull(reports, data)
		check(err)
		fields := bytes.Split(data, []byte{0})
		if len(fields) != 4 || string(fields[1]) != filepath.Base(helper) {
			t.Fatalf("process report %q", data)
		}
		return fields[0]
	}
	pid := readInfo()
	check(s.WindowChange(31, 143))
	check(s.Signal("INFO@sshore"))
	if !bytes.Equal(pid, readInfo()) {
		t.Fatal("process changed during resize")
	}
	_, err = io.WriteString(input, "watch-size 143x31\rexit\r")
	check(err)
	check(s.Wait())
	if !bytes.Contains(output.Bytes(), []byte("SIZE_MATCH")) {
		t.Fatalf("terminal output %q", output.Bytes())
	}
}
