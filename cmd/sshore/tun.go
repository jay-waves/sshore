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
	"strconv"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/tun"
)

type tunnelPlatform interface {
	runWorker([]string) (int, error)
	launchForward(resourceConfig) (ResourceRecord, error)
	newDaemon(*daemonTasks) daemonTunnel
}

type reverseTunnelPlatform interface {
	startReverse(protocol, name string) (int, error)
	connectReverse(workerID, protocol string) (net.Conn, error)
}

type daemonTunnel interface {
	runForward(context.Context, resourceConfig, *jsontext.Encoder, net.Conn, io.Writer, localDaemonRequest, *daemonResourceTask) error
	close()
}

var tunnelBackend tunnelPlatform

var errReverseTunUnsupported = errors.New("eBPF tunnel worker requires Linux")

type tunConfig struct {
	Host       string
	Name       string
	Protocol   string
	SSH        []string
	Reverse    bool
	VirtualIP  string
	WorkerID   string
	Connection *recentConnection
	ResumePID  int
	ApprovalID string
}

func startTun(tunnel tunConfig) (int, error) {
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
	if n.Protocol != "tcp" && n.Protocol != "udp" {
		return fmt.Errorf("tunnel protocol must be tcp or udp")
	}
	if n.Reverse {
		if n.VirtualIP != tun.ReverseAddress || !validRequestID(n.WorkerID) || n.Connection == nil || n.Connection.Host != n.Host || n.ResumePID <= 0 || !validRequestID(n.ApprovalID) {
			return fmt.Errorf("invalid reverse tunnel")
		}
		if err := validateRecentConnection(*n.Connection); err != nil {
			return err
		}
		return nil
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
	peer, err := tunnelPeerAddress(connection.process.Destination().PeerIP)
	if err != nil {
		closeConnection()
		return nil, nil, err
	}
	debugf("starting %s tunnel to SSH peer %s", config.Protocol, peer)
	port, err := strconv.ParseUint(connection.process.Destination().Port, 10, 16)
	if err != nil || port == 0 {
		closeConnection()
		return nil, nil, fmt.Errorf("invalid SSH peer port %q", connection.process.Destination().Port)
	}
	device, err := network.Start(ctx, peer, uint16(port), config.transportProtocol(), tunDialer{mux: connection.mux})
	if err != nil {
		closeConnection()
		return nil, nil, err
	}
	debugf("tunnel established: peer=%s:%d address=%s", peer, port, device.Addr())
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
	operation := operation{Kind: "tunnel", Name: n.Name, Protocol: n.Protocol, VirtualIP: n.VirtualIP, WorkerID: n.WorkerID}
	routeRequest := approvedResourceRequest(n.Connection.Session, n.ResumePID, n.ApprovalID, operation)
	peer := service.peerTask("tunnel")
	routeRequest.Peer = &peer
	var destination sshio.Destination
	carrier, err := openResourceRoute(ctx, *n.Connection, routeRequest, service.auth, &destination, service.observePeer)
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
		for {
			stream, err := mux.AcceptStream()
			if err != nil {
				remoteDone <- err
				return
			}
			go serveTunFlow(stream)
		}
	}()
	var startup resourceStartup
	if err := readControlJSON(control, &startup); err != nil {
		return fmt.Errorf("start reverse tunnel on %s: %w", n.Host, err)
	}
	if startup.Error != "" {
		return fmt.Errorf("start reverse tunnel on %s: %s", n.Host, startup.Error)
	}
	go func() {
		_, err := io.Copy(io.Discard, control)
		remoteDone <- err
	}()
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
