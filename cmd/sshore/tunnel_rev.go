package main

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net"

	sshio "github.com/jay-waves/sshore/internal/ssh"
)

func (tasks *daemonTasks) runReverseTunnel(ctx context.Context, config resourceConfig, enc *jsontext.Encoder, client net.Conn, log io.Writer, request localDaemonRequest, task *daemonResourceTask) error {
	n := *config.Tunnel
	if err := n.validate(); err != nil {
		return err
	}
	service := &resourceService{record: config.record(), accountID: config.AccountID, auth: config.Auth, directory: request.Directory, log: log}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	commit := awaitResourceCommit(jsontext.NewDecoder(io.LimitReader(client, daemonBodyLimit)), cancel)
	operation := operation{Kind: "tunnel", Name: n.Name, Protocol: n.Protocol, VirtualIP: n.VirtualIP, WorkerID: n.WorkerID}
	routeRequest := approvedResourceRequest(n.Connection.Session, n.ResumePID, n.ApprovalID, operation)
	peer := service.peerTask("network tunnel")
	routeRequest.Peer = &peer
	var destination sshio.Destination
	carrier, err := openIndependentResource(ctx, *n.Connection, routeRequest, service.auth, &destination, service.observePeer)
	if err != nil {
		return err
	}
	defer carrier.Close()
	mux, err := sshio.NewStreamMux(carrier, true)
	if err != nil {
		return err
	}
	defer mux.Close()
	control, err := mux.OpenStream()
	if err != nil {
		return err
	}
	defer control.Close()
	remoteDone := make(chan error, 2)
	go func() {
		_, err := io.Copy(io.Discard, control)
		remoteDone <- err
	}()
	go func() {
		for {
			stream, err := mux.AcceptStream()
			if err != nil {
				remoteDone <- err
				return
			}
			go serveNetworkFlow(stream)
		}
	}()
	var startup resourceStartup
	if err := readControlJSON(control, &startup); err != nil {
		return fmt.Errorf("start reverse tunnel on %s: %w", n.Host, err)
	}
	if startup.Error != "" {
		return fmt.Errorf("start reverse tunnel on %s: %s", n.Host, startup.Error)
	}
	service.record.HostIP = n.VirtualIP
	stopRoute := func() error {
		_ = control.Close()
		_ = mux.Close()
		return carrier.Close()
	}
	if err := tasks.handoffResource(ctx, client, enc, task, service.record, nil, commit, func(resourceStopMode) (bool, error) {
		return false, stopRoute()
	}); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			_ = stopRoute()
			return ctx.Err()
		case err := <-remoteDone:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil && err != io.EOF && !errors.Is(err, net.ErrClosed) {
				return fmt.Errorf("reverse tunnel route closed: %w", err)
			}
			return nil
		}
	}
}
