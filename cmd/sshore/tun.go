package main

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/tun"
)

type tunConfig struct {
	Host     string
	Target   netip.Addr
	Protocol string
	SSH      []string
	Reverse  bool
	WSL      bool `json:"WSL,omitzero"`
}

func startTun(tunnel tunConfig) (int, error) {
	if tunnel.Reverse {
		if err := tunnel.validate(); err != nil {
			return 2, err
		}
		record, err := launchResourceBackground(context.Background(), resourceConfig{Tunnel: &tunnel}, "")
		if err != nil {
			return 1, fmt.Errorf("reverse tunnel %s: %w", tunnel.Host, err)
		}
		reportResourceStartup(record)
		fmt.Fprintln(os.Stdout, record.HostIP)
		return 0, nil
	}
	return runNativeTunnelConfig(context.Background(), tunnel)
}

func validateTunnelHost(host string) error {
	if host == "." || host == ".." {
		return usage("tunnel requires an SSH host")
	}
	return validateHostOperand("tunnel", host)
}

func (n tunConfig) validate() error {
	if n.WSL && (n.Reverse || len(n.SSH) != 0) {
		return fmt.Errorf("WSL tunnels require a forward connection without SSH options")
	}
	if !tun.ValidTarget(n.Target) {
		return fmt.Errorf("invalid tunnel target %s", n.Target)
	}
	if tun.ParseProtocol(n.Protocol) == 0 {
		return fmt.Errorf("tunnel protocol must be tcp, udp, dns or quic")
	}
	return validateTunnelHost(n.Host)
}

func (n tunConfig) transportProtocol() tun.Protocol {
	return tun.ParseProtocol(n.Protocol)
}

func (tasks *daemonTasks) runReverseTun(ctx context.Context, config resourceConfig, enc *jsontext.Encoder, client net.Conn, log io.Writer, request localDaemonRequest, task *daemonResourceTask) error {
	n := *config.Tunnel
	if err := n.validate(); err != nil {
		return err
	}
	service := &resourceService{record: config.record(), accountID: config.AccountID, auth: config.Auth, directory: request.Directory, log: log}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	commit := awaitResourceCommit(jsontext.NewDecoder(io.LimitReader(client, daemonBodyLimit)), cancel)
	peer := service.peerTask("tunnel")
	connection := remoteService(sshConnectionOptions(options{host: n.Host, ssh: n.SSH}), remoteServiceRequest{
		Operation: "tun-reverse-agent", TunnelTarget: n.Target, Protocol: n.Protocol, Peer: &peer, onHost: service.observePeer,
	})
	connection.Confirm, connection.Secret = service.auth.callbacks()
	process, err := sshio.Start(ctx, withSSHDiagnostics(connection, service.logWriter(), service.auth), service.logWriter())
	if err != nil {
		return err
	}
	defer process.CloseAndWait()
	mux, err := sshio.NewTunnelMux(process, true)
	if err != nil {
		return err
	}
	defer mux.Close()
	control, err := mux.OpenStream()
	if err != nil {
		return err
	}
	defer control.Close()
	if reply, err := readMessage(control); err != nil {
		return fmt.Errorf("start reverse tunnel on %s: %w", n.Host, err)
	} else if err := peerError(reply, "reverse tunnel agent"); err != nil {
		return err
	} else if reply.Type != "resource_ready" {
		return fmt.Errorf("unexpected reverse tunnel response: %s", reply.Type)
	}
	data, err := mux.AcceptStream()
	if err != nil {
		return fmt.Errorf("open reverse tunnel on %s: %w", n.Host, err)
	}
	defer data.Close()
	inner, err := sshio.NewTunnelMux(data, true)
	if err != nil {
		return err
	}
	defer inner.Close()
	reverseControl, err := inner.OpenStream()
	if err != nil {
		return err
	}
	defer reverseControl.Close()
	var startup resourceStartup
	if err := readControlJSON(reverseControl, &startup); err != nil {
		return fmt.Errorf("start reverse tunnel on %s: %w", n.Host, err)
	}
	if startup.Error != "" {
		return fmt.Errorf("start reverse tunnel on %s: %s", n.Host, startup.Error)
	}
	addr, err := netip.ParseAddr(startup.HostIP)
	if err != nil || !tun.IsVirtual(addr) {
		return fmt.Errorf("invalid reverse tunnel address %q", startup.HostIP)
	}
	service.record.HostIP = startup.HostIP
	service.record.Direction = "->"
	stopRoute := func() error {
		_ = reverseControl.Close()
		_ = inner.Close()
		_ = mux.Close()
		return process.Close()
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
		case result := <-acceptTunnelFlow(inner):
			if result.err != nil {
				if ctx.Err() != nil || errors.Is(result.err, net.ErrClosed) || result.err == io.EOF {
					return nil
				}
				return fmt.Errorf("reverse tunnel route closed: %w", result.err)
			}
			go tun.ServeFlow(result.stream, n.Target, n.transportProtocol())
		}
	}
}

type tunnelFlowResult struct {
	stream sshio.Stream
	err    error
}

func acceptTunnelFlow(mux *sshio.StreamMux) <-chan tunnelFlowResult {
	result := make(chan tunnelFlowResult, 1)
	go func() {
		stream, err := mux.AcceptStream()
		result <- tunnelFlowResult{stream: stream, err: err}
	}()
	return result
}
