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

type tunnelPlatform interface {
	runWorker([]string) (int, error)
	launchForward(resourceConfig) (ResourceRecord, error)
	newDaemon(*daemonTasks) daemonTunnel
	serveReverseAgent(*stdioPipe, string, peerRecord, netip.Addr) error
}

type daemonTunnel interface {
	runForward(context.Context, resourceConfig, *jsontext.Encoder, net.Conn, io.Writer, localDaemonRequest, *daemonResourceTask) error
	close()
}

var tunnelBackend tunnelPlatform

var errReverseTunUnsupported = errors.New("eBPF tunnel worker requires Linux")

type tunConfig struct {
	Host     string
	Target   netip.Addr
	Name     string
	Protocol string
	SSH      []string
	Reverse  bool
	WorkerID string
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
	if tunnelBackend == nil {
		return 2, usage("tunnel is supported on Linux and Windows amd64")
	}
	config := resourceConfig{Tunnel: &tunnel}
	record, err := tunnelBackend.launchForward(config)
	if err != nil {
		return 1, fmt.Errorf("tunnel %s: %w", tunnel.Host, err)
	}
	reportResourceStartup(record)
	fmt.Fprintln(os.Stdout, record.HostIP)
	return 0, nil
}

func validateTunnelHost(host string) error {
	if host == "." || host == ".." {
		return usage("tunnel requires an SSH host")
	}
	return validateHostOperand("tunnel", host)
}

func (n tunConfig) validate() error {
	if err := validOptionalAlias(n.Name); err != nil {
		return err
	}
	if !tun.ValidTarget(n.Target) {
		return fmt.Errorf("invalid tunnel target %s", n.Target)
	}
	if n.Protocol != "tcp" && n.Protocol != "udp" {
		return fmt.Errorf("tunnel protocol must be tcp or udp")
	}
	return validateTunnelHost(n.Host)
}

func (n tunConfig) transportProtocol() tun.Protocol {
	if n.Protocol == "udp" {
		return tun.ProtocolUDP
	}
	return tun.ProtocolTCP
}

func (tasks *daemonTasks) runTunTask(ctx context.Context, config resourceConfig, enc *jsontext.Encoder, client net.Conn, log io.Writer, request localDaemonRequest, task *daemonResourceTask) error {
	if config.Tunnel.Reverse {
		return tasks.runReverseTun(ctx, config, enc, client, log, request, task)
	}
	if tasks.tunnel == nil {
		return usage("tunnel is supported on Linux and Windows amd64")
	}
	return tasks.tunnel.runForward(ctx, config, enc, client, log, request, task)
}

func openTunDevice(ctx context.Context, network *tun.Network, config tunConfig, service *resourceService, env []string) (*tunAgent, *tun.Session, error) {
	connection, err := openTunAgent(ctx, config, service, env)
	if err != nil {
		return nil, nil, err
	}
	closeConnection := func() {
		_ = connection.mux.Close()
		connection.process.CloseAndWait()
	}
	dst := connection.process.Destination()
	peer, err := tunnelPeerAddress(dst.PeerIP)
	if err != nil {
		closeConnection()
		return nil, nil, err
	}
	resource := tun.Resource{Host: config.Host, SSHUser: dst.User, SSHAddress: net.JoinHostPort(dst.Host, dst.Port), Target: config.Target}
	device, err := network.Start(ctx, resource, config.transportProtocol(), tunDialer{mux: connection.mux})
	if err != nil {
		closeConnection()
		return nil, nil, err
	}
	debugf("tunnel established: peer=%s target=%s address=%s", peer, config.Target, device.Addr())
	return connection, device, nil
}

func tunnelPeerAddress(value string) (netip.Addr, error) {
	peer, err := netip.ParseAddr(value)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("tunnel requires a direct SSH connection to a usable IPv4 address")
	}
	peer = peer.Unmap()
	if peer.Is6() {
		return netip.Addr{}, fmt.Errorf("IPv6 SSH peers are not supported by tunnel yet; use an IPv4 SSH destination")
	}
	if !peer.IsGlobalUnicast() {
		return netip.Addr{}, fmt.Errorf("tunnel requires a direct SSH connection to a usable IPv4 address")
	}
	return peer, nil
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
	mux, err := sshio.NewStreamMux(process, true)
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
	inner, err := sshio.NewStreamMux(data, true)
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
			go serveTunFlow(result.stream, n.Target, n.Protocol)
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
