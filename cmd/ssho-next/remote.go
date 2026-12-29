package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
)

// The SSH exec command is constant. Paths travel on stdin, never through a shell.
func reportEndpoint() error {
	name, err := io.ReadAll(io.LimitReader(os.Stdin, 4097))
	if err != nil {
		return err
	}
	path := string(name)
	if len(name) > 4096 || !filepath.IsAbs(path) || filepath.Base(path) != "endpoint" {
		return fmt.Errorf("expected absolute endpoint path")
	}
	if err = sys.CheckPrivateStatePath(filepath.Dir(path), true); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(os.Stdout, io.LimitReader(f, 256))
	return err
}

func remote(host, path string, args []string) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, err := ssh.Dial(ctx, ssh.Options{Host: host, Args: args, Directory: cwd, Environment: os.Environ(), RequireKnownHost: true})
	if err != nil {
		return err
	}
	defer client.Close()
	timeout := time.AfterFunc(10*time.Second, func() { client.Close() })
	defer timeout.Stop()
	p, err := client.Start("ssho-next endpoint", os.Stderr)
	if err != nil {
		return err
	}
	defer p.Close()
	if _, err = io.WriteString(p, path); err != nil {
		return err
	}
	if err = p.CloseWrite(); err != nil {
		return err
	}
	file, err := io.ReadAll(io.LimitReader(p, 257))
	if err != nil {
		return err
	}
	if len(file) > 256 {
		return fmt.Errorf("invalid remote endpoint")
	}
	if err = p.Wait(); err != nil {
		return err
	}
	timeout.Stop()
	return connect(file, func(ctx context.Context, _ string, address string) (net.Conn, error) {
		return client.DialTCP(ctx, address)
	}, frame{Op: "attach"})
}
