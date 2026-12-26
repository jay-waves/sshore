package main

import (
	"bytes"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/ptyipc"
	"golang.org/x/crypto/ssh"
)

type pipes struct{ *os.File }

func (pipes) Write(b []byte) (int, error) { return os.Stdout.Write(b) }
func (pipes) LocalAddr() net.Addr         { return &net.UnixAddr{Name: "ssho-pty", Net: "pipe"} }
func (pipes) RemoteAddr() net.Addr        { return &net.UnixAddr{Name: "ssho", Net: "pipe"} }

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type options struct {
	stdio, vsock bool
	sshPipe      bool
	interactive  func() error
	defaults     launch
}

func run() error {
	var o options
	flag.BoolVar(&o.stdio, "stdio", false, "Serve local PTY sessions over inherited pipes")
	flag.BoolVar(&o.sshPipe, "stdio-ssh", false, "Serve SSH over inherited pipes")
	host := flag.String("host-key", "", "Worker private key")
	client := flag.String("authorized-key", "", "Allowed client public key")
	user := flag.String("user", "ssho", "SSH account label")
	platformFlags(&o)
	flag.Parse()
	if o.interactive != nil {
		if o.stdio || o.sshPipe {
			return fmt.Errorf("choose one PTY transport")
		}
		return o.interactive()
	}
	if flag.NArg() != 0 || (o.stdio || o.sshPipe) == o.vsock || o.stdio && o.sshPipe {
		return fmt.Errorf("expected one PTY transport")
	}
	conn, err := o.connect()
	if err != nil {
		return err
	}
	defer conn.Close()
	if o.stdio {
		return ptyipc.Serve(conn, func(s *ptyipc.Session) { o.defaults.local(s) })
	}
	if *host == "" || *client == "" {
		dir := os.Getenv("SSHO_WORKER_KEYS")
		if dir == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			dir = filepath.Join(home, ".ssh")
		}
		if *host == "" {
			*host = filepath.Join(dir, "ssho_host")
		}
		if *client == "" {
			*client = filepath.Join(dir, "ssho_client.pub")
		}
	}
	private, err := os.ReadFile(*host)
	if err != nil {
		return err
	}
	signer, err := ssh.ParsePrivateKey(private)
	clear(private)
	if err != nil {
		return err
	}
	public, err := os.ReadFile(*client)
	if err != nil {
		return err
	}
	allowed, _, _, _, err := ssh.ParseAuthorizedKey(public)
	if err != nil {
		return err
	}
	config := &ssh.ServerConfig{PublicKeyCallback: func(meta ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if meta.User() != *user || !bytes.Equal(k.Marshal(), allowed.Marshal()) {
			return nil, os.ErrPermission
		}
		return nil, nil
	}}
	config.AddHostKey(signer)
	server, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return err
	}
	defer server.Close()
	if o.vsock {
		if err := conn.SetDeadline(time.Time{}); err != nil {
			return err
		}
	}
	go ssh.DiscardRequests(requests)
	var workers sync.WaitGroup
	for ch := range channels {
		if ch.ChannelType() != "session" {
			ch.Reject(ssh.UnknownChannelType, "expected session")
			continue
		}
		workers.Go(func() { serveSSH(ch, o.defaults) })
	}
	workers.Wait()
	return nil
}
