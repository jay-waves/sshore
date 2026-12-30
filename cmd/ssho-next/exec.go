package main

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/jay-waves/sshore/internal/shellcmd"
	"github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sshfront"
)

const execCommand = "ssho-next exec"
const commandLimit = 1 << 20

type exitCode int

func (code exitCode) Error() string   { return fmt.Sprintf("exit status %d", code) }
func (code exitCode) ExitStatus() int { return int(code) }

func status(code int, err error) error {
	if err != nil || code == 0 {
		return err
	}
	return exitCode(code)
}

func runExec(cliArguments) error {
	return serveCommand(context.Background(), os.Stdin, os.Stdout, os.Stderr)
}

func serveCommand(ctx context.Context, in io.Reader, out, diag io.Writer) error {
	data, err := ssh.ReadControlFrame(in, commandLimit)
	if err != nil {
		return err
	}
	var cmd shellcmd.Command
	if err = json.Unmarshal(data, &cmd); err != nil {
		return err
	}
	return cmd.Run(ctx, in, out, diag)
}

// A single length-prefixed command precedes raw stdin. Never retry after
// writing the request: the remote program may already have started.
func execute(host string, args []string, cmd shellcmd.Command) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if host == "" {
		return cmd.Run(ctx, os.Stdin, os.Stdout, os.Stderr)
	}
	data, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	client, err := sshfront.Dial(ctx, connectionOptions(host, args, cwd), "ssho-next", os.Stderr)
	if err != nil {
		return err
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	p, err := client.Start(execCommand, os.Stderr)
	if err != nil {
		return err
	}
	defer p.Close()
	if err = ssh.WriteControlFrame(p, data, commandLimit); err != nil {
		return err
	}
	go func() { io.Copy(p, os.Stdin); p.CloseWrite() }()
	if _, err = io.Copy(os.Stdout, p); err != nil {
		return err
	}
	return p.Wait()
}
