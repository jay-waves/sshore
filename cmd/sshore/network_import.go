package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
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
	"strings"
	"sync"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/tun"
)

type networkConfig struct {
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

type linuxNetworkWorkerRequest struct {
	Config      resourceConfig
	Directory   string
	Environment []string
}

func importResourceName(host string) string {
	if validSession(host) == nil {
		return host
	}
	var base strings.Builder
	separator := false
	for _, r := range host {
		valid := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-'
		if valid {
			base.WriteRune(r)
			separator = r == '-' || r == '_'
		} else if base.Len() > 0 && !separator {
			base.WriteByte('-')
			separator = true
		}
	}
	name := strings.Trim(base.String(), "-_")
	if name == "" {
		name = "host"
	}
	digest := sha256.Sum256([]byte(host))
	suffix := "-" + hex.EncodeToString(digest[:4])
	if len(name) > 48-len(suffix) {
		name = strings.TrimRight(name[:48-len(suffix)], "-_")
	}
	return name + suffix
}

func startNetworkImport(host string, sshArgs []string) (int, error) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		return 2, usage("network import is supported on Linux and Windows")
	}
	host, protocol, err := parseImportProtocol(host)
	if err != nil {
		return 2, err
	}
	if err := validateImportHost(host); err != nil {
		return 2, err
	}
	config := resourceConfig{Network: &networkConfig{Host: host, Name: importResourceName(host), Protocol: protocol, SSH: sshArgs}}
	var worker *linuxNetworkWorker
	if runtime.GOOS == "linux" {
		worker, config.Network.WorkerID, err = startLinuxNetworkWorker()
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

func (n networkConfig) validate() error {
	if err := validSession(n.Name); err != nil {
		return err
	}
	if n.Protocol != "tcp" && n.Protocol != "udp" {
		return fmt.Errorf("network protocol must be tcp or udp")
	}
	if n.Reverse {
		if n.VirtualIP != tun.ReverseAddress || !validRequestID(n.WorkerID) || n.Connection == nil || n.Connection.Host != n.Host || n.ResumePID <= 0 || !validRequestID(n.ApprovalID) {
			return fmt.Errorf("invalid reverse network import")
		}
		if err := validateRecentConnection(*n.Connection); err != nil {
			return err
		}
		return nil
	}
	return validateImportHost(n.Host)
}

func (n networkConfig) transportProtocol() tun.Protocol {
	if n.Protocol == "udp" {
		return tun.ProtocolUDP
	}
	return tun.ProtocolTCP
}

func (tasks *daemonTasks) runNetworkImport(ctx context.Context, config resourceConfig, enc *jsontext.Encoder, client net.Conn, log io.Writer, request localDaemonRequest, task *daemonResourceTask) error {
	if config.Network.Reverse {
		return tasks.runReverseNetworkImport(ctx, config, enc, client, log, request, task)
	}
	if runtime.GOOS == "linux" {
		return tasks.runLinuxNetworkImportWorker(ctx, config, enc, client, request, task)
	}
	if runtime.GOOS == "windows" {
		return tasks.runElevatedWindowsNetworkImport(ctx, config, enc, client, log, request, task)
	}
	n := *config.Network
	if err := n.validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dec := jsontext.NewDecoder(io.LimitReader(client, daemonBodyLimit))
	commit := awaitResourceCommit(dec, cancel)
	service := &resourceService{record: config.record(), auth: config.Auth, directory: request.Directory, log: log}
	connection, device, err := openNetworkTunnel(ctx, &tasks.network, n, service, request.Env)
	if err != nil {
		return err
	}
	defer connection.process.CloseAndWait()
	defer connection.mux.Close()
	defer device.Close()
	go func() {
		_, _ = io.Copy(io.Discard, connection.control)
		cancel()
	}()
	service.record.HostIP = device.Addr().String()
	if err := tasks.handoffResource(ctx, client, enc, task, service.record, nil, commit, func() error {
		cancel()
		return nil
	}); err != nil {
		return err
	}
	<-device.Done()
	return nil
}

func (tasks *daemonTasks) runLinuxNetworkImportWorker(ctx context.Context, config resourceConfig, enc *jsontext.Encoder, client net.Conn, request localDaemonRequest, task *daemonResourceTask) error {
	n := *config.Network
	if err := n.validate(); err != nil {
		return err
	}
	if !validRequestID(n.WorkerID) {
		return errors.New("Linux network tunnel requires its privileged worker")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dec := jsontext.NewDecoder(io.LimitReader(client, daemonBodyLimit))
	commit := awaitResourceCommit(dec, cancel)
	worker, err := connectLinuxNetworkWorker(n.WorkerID, 'f', n.Protocol)
	if err != nil {
		return err
	}
	defer worker.Close()
	requestData := linuxNetworkWorkerRequest{Config: config, Directory: request.Directory, Environment: request.Env}
	if err := json.MarshalEncode(jsontext.NewEncoder(worker), requestData); err != nil {
		return err
	}
	var startup resourceStartup
	if err := json.UnmarshalDecode(jsontext.NewDecoder(io.LimitReader(worker, daemonBodyLimit)), &startup); err != nil {
		return fmt.Errorf("Linux network worker startup: %w", err)
	}
	if startup.Error != "" {
		return errors.New(startup.Error)
	}
	if startup.UID != config.UID {
		return errors.New("invalid Linux network worker startup record")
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
	if err := tasks.handoffResource(ctx, client, enc, task, startup.resourceRecord, nil, commit, stopWorker); err != nil {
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
			return fmt.Errorf("Linux network worker stopped: %w", err)
		}
		return errors.New("Linux network worker stopped unexpectedly")
	}
}

func openNetworkTunnel(ctx context.Context, network *tun.Network, config networkConfig, service *resourceService, env []string) (*networkAgentConnection, *tun.Session, error) {
	connection, err := openNetworkAgent(ctx, config, service, env)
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
	device, err := network.Start(ctx, peer, uint16(port), config.transportProtocol(), networkDialer{mux: connection.mux})
	if err != nil {
		closeConnection()
		return nil, nil, err
	}
	return connection, device, nil
}

type networkAgentConnection struct {
	process *sshio.Process
	mux     *sshio.StreamMux
	control sshio.Stream
}

func openNetworkAgent(ctx context.Context, config networkConfig, service *resourceService, env []string) (*networkAgentConnection, error) {
	auth := service.auth
	connection := remoteService(sshio.Options{
		Host: config.Host, Args: config.SSH, Environment: env, Directory: service.directory,
	}, remoteServiceRequest{Operation: "network-agent", onHost: service.observePeer})
	connection.Confirm, connection.Secret = auth.callbacks()
	process, err := sshio.Start(ctx, withSSHDiagnostics(connection, service.logWriter(), auth), service.logWriter())
	if err != nil {
		return nil, err
	}
	mux, err := sshio.NewStreamMux(process, true)
	if err != nil {
		process.CloseAndWait()
		return nil, err
	}
	control, err := mux.OpenStream()
	if err != nil {
		mux.Close()
		process.CloseAndWait()
		return nil, err
	}
	reply, err := readMessage(control)
	if err == nil {
		err = peerError(reply, "network service")
	}
	if err == nil && reply.Type != "resource_ready" {
		err = fmt.Errorf("unexpected network setup response: %s", reply.Type)
	}
	if err != nil {
		mux.Close()
		process.CloseAndWait()
		return nil, err
	}
	return &networkAgentConnection{process: process, mux: mux, control: control}, nil
}

type networkDialer struct{ mux *sshio.StreamMux }

func (d networkDialer) DialTCP(ctx context.Context, target netip.AddrPort) (net.Conn, error) {
	stream, err := d.open(ctx, 't', target.Port())
	if err != nil {
		return nil, err
	}
	return stream, nil
}

func (d networkDialer) DialUDP(ctx context.Context, target netip.AddrPort) (net.PacketConn, error) {
	stream, err := d.open(ctx, 'u', target.Port())
	if err != nil {
		return nil, err
	}
	return newSSHUDPConn(stream, target), nil
}

func (d networkDialer) open(ctx context.Context, protocol byte, port uint16) (sshio.Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stream, err := d.mux.OpenStream()
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = stream.SetDeadline(time.Now()) })
	if deadline, ok := ctx.Deadline(); ok {
		_ = stream.SetDeadline(deadline)
	}
	if err = ctx.Err(); err == nil {
		err = writeNetworkTarget(stream, protocol, port)
	}
	if err == nil {
		err = readNetworkResult(stream)
	}
	stop()
	_ = stream.SetDeadline(time.Time{})
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		_ = stream.Close()
		return nil, err
	}
	return stream, nil
}

func writeNetworkTarget(stream sshio.Stream, protocol byte, port uint16) error {
	var request [3]byte
	request[0] = protocol
	binary.BigEndian.PutUint16(request[1:], port)
	_, err := stream.Write(request[:])
	return err
}

func readNetworkResult(stream sshio.Stream) error {
	var result [1]byte
	if _, err := io.ReadFull(stream, result[:]); err != nil {
		return err
	}
	if result[0] != 0 {
		return fmt.Errorf("remote network connection failed")
	}
	return nil
}

type sshUDPConn struct {
	stream     sshio.Stream
	datagram   *sshio.Datagram
	target     netip.AddrPort
	writeMu    sync.Mutex
	writeFrame *sshio.DatagramPacket
}

func newSSHUDPConn(stream sshio.Stream, target netip.AddrPort) *sshUDPConn {
	return &sshUDPConn{stream: stream, datagram: sshio.NewDatagram(stream), target: target}
}

func (c *sshUDPConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, err := c.datagram.ReadPacket(p)
	if err != nil {
		return 0, nil, err
	}
	return n, net.UDPAddrFromAddrPort(c.target), nil
}

func (c *sshUDPConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.writeFrame == nil || len(c.writeFrame.Payload()) < len(p) {
		size := max(len(p), 2048)
		c.writeFrame = sshio.NewDatagramPacket(size)
	}
	packet := c.writeFrame
	copy(packet.Payload(), p)
	if err := c.datagram.WritePacket(packet, len(p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *sshUDPConn) Close() error { return c.stream.Close() }
func (c *sshUDPConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4zero, Port: 0}
}
func (c *sshUDPConn) SetDeadline(t time.Time) error     { return c.stream.SetDeadline(t) }
func (c *sshUDPConn) SetReadDeadline(t time.Time) error { return c.stream.SetReadDeadline(t) }
func (c *sshUDPConn) SetWriteDeadline(t time.Time) error {
	return c.stream.SetWriteDeadline(t)
}

var _ tun.Dialer = networkDialer{}
var _ net.PacketConn = (*sshUDPConn)(nil)
