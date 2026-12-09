package main

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"sync"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/tun"
)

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

type linuxTunWorkerRequest struct {
	Config      resourceConfig
	Directory   string
	Environment []string
}

func startTun(host string, sshArgs []string, name string) (int, error) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		return 2, usage("tunnel is supported on Linux and Windows")
	}
	host, protocol, err := parseImportProtocol(host)
	if err != nil {
		return 2, err
	}
	if err := validateImportHost(host); err != nil {
		return 2, err
	}
	config := resourceConfig{Tunnel: &tunConfig{Host: host, Name: name, Protocol: protocol, SSH: sshArgs}}
	var worker *linuxTunWorker
	if runtime.GOOS == "linux" {
		worker, config.Tunnel.WorkerID, err = startLinuxTunWorker()
		if err != nil {
			return 1, fmt.Errorf("tunnel %s: %w", host, err)
		}
	}
	record, err := launchResourceBackground(context.Background(), config, "")
	if err != nil {
		worker.stop()
		return 1, fmt.Errorf("tunnel %s: %w", host, err)
	}
	worker.detach()
	reportResourceStartup(record)
	fmt.Fprintln(os.Stdout, record.HostIP)
	return 0, nil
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
	return validateImportHost(n.Host)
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
	if runtime.GOOS == "linux" {
		return tasks.runLinuxTunWorker(ctx, config, enc, client, request, task)
	}
	if runtime.GOOS == "windows" {
		return tasks.runWindowsTunWorker(ctx, config, enc, client, log, request, task)
	}
	return fmt.Errorf("tunnel is supported on Linux and Windows")
}

func (tasks *daemonTasks) runLinuxTunWorker(ctx context.Context, config resourceConfig, enc *jsontext.Encoder, client net.Conn, request localDaemonRequest, task *daemonResourceTask) error {
	n := *config.Tunnel
	if err := n.validate(); err != nil {
		return err
	}
	if !validRequestID(n.WorkerID) {
		return errors.New("Linux tunnel requires its privileged worker")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dec := jsontext.NewDecoder(io.LimitReader(client, daemonBodyLimit))
	commit := awaitResourceCommit(dec, cancel)
	worker, err := connectLinuxTunWorker(n.WorkerID, 'f', n.Protocol)
	if err != nil {
		return err
	}
	defer worker.Close()
	requestData := linuxTunWorkerRequest{Config: config, Directory: request.Directory, Environment: request.Env}
	if err := json.MarshalEncode(jsontext.NewEncoder(worker), requestData); err != nil {
		return err
	}
	var startup resourceStartup
	if err := json.UnmarshalDecode(jsontext.NewDecoder(io.LimitReader(worker, daemonBodyLimit)), &startup); err != nil {
		return fmt.Errorf("Linux tunnel worker startup: %w", err)
	}
	if startup.Error != "" {
		return errors.New(startup.Error)
	}
	if startup.UID != config.UID {
		return errors.New("invalid Linux tunnel worker startup record")
	}
	workerDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, worker)
		workerDone <- err
	}()
	stopped := make(chan struct{})
	var stopOnce sync.Once
	stopWorker := func() error {
		stopOnce.Do(func() { close(stopped) })
		return worker.Close()
	}
	if err := tasks.handoffResource(ctx, client, enc, task, startup.resourceRecord, nil, commit, func(resourceStopMode) (bool, error) {
		return false, stopWorker()
	}); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		_ = stopWorker()
		return nil
	case err := <-workerDone:
		if ctx.Err() != nil {
			return nil
		}
		select {
		case <-stopped:
			return nil
		default:
		}
		if err != nil {
			return fmt.Errorf("Linux tunnel worker stopped: %w", err)
		}
		return errors.New("Linux tunnel worker stopped unexpectedly")
	}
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
	peer, err := netip.ParseAddr(connection.process.Destination().PeerIP)
	if err != nil || !peer.Is4() || !peer.IsGlobalUnicast() {
		closeConnection()
		return nil, nil, fmt.Errorf("tunnel requires a direct SSH connection to a usable IPv4 address")
	}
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
	return connection, device, nil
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
