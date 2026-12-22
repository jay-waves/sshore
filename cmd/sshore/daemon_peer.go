package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	sshio "github.com/jay-waves/sshore/pty/legacy/ssh"
	"github.com/lesismal/arpc"
)

type peerControl struct {
	ssh    *sshio.Client
	rpc    *arpc.Client
	record daemonRecord
}

func openPeerControl(ctx context.Context, route options) (*peerControl, error) {
	client, err := dialAccount(ctx, withSSHDiagnostics(sshConnectionOptions(route), os.Stderr, nil), os.Stderr)
	if err != nil {
		return nil, err
	}
	link := &peerControl{ssh: client}
	link.record, err = remoteDaemonEndpoint(ctx, client)
	if err == nil && link.record.UID != "" {
		link.rpc, err = newDaemonRPCClient(func() (net.Conn, error) {
			return client.DialTCP(ctx, link.record.ControlAddress)
		})
	}
	if err != nil {
		link.close()
		return nil, err
	}
	return link, nil
}

func (link *peerControl) close() {
	if link.rpc != nil {
		link.rpc.Stop()
	}
	link.ssh.Close()
}

func peerCall[Request, Reply any](ctx context.Context, link *peerControl, method string, body Request) (reply Reply, err error) {
	if link.rpc == nil {
		return reply, errors.New("no remote daemon is running")
	}
	err = controlCall(ctx, link.rpc, link.record.daemonEndpoint, method, body, &reply)
	return reply, err
}

func waitRemoteDaemonShutdown(ctx context.Context, client *sshio.Client, previous string) error {
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		current, err := remoteDaemonEndpoint(ctx, client)
		if err != nil {
			return fmt.Errorf("verify remote daemon shutdown: %w", err)
		}
		if current.UID == "" {
			return nil
		}
		if current.UID != previous {
			return errors.New("remote daemon changed during shutdown")
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("remote daemon did not stop: %w", ctx.Err())
		case <-tick.C:
		}
	}
}
