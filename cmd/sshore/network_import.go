package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/tun/dev"
)

type networkConfig struct {
	Host string
	Name string
	SSH  []string
}

func networkResourceName(host string) string {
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
	if err := validateImportHost(host); err != nil {
		return 2, err
	}
	config := resourceConfig{Network: &networkConfig{Host: host, Name: networkResourceName(host), SSH: sshArgs}}
	record, err := launchResourceBackground(context.Background(), config, "")
	if err != nil {
		return 1, fmt.Errorf("import network %s: %w", host, err)
	}
	reportResourceStartup(record)
	fmt.Fprintln(os.Stdout, record.HostIP)
	return 0, nil
}

func (n networkConfig) validate() error {
	if err := validSession(n.Name); err != nil {
		return err
	}
	return validateImportHost(n.Host)
}

func (tasks *daemonTasks) runNetworkImport(ctx context.Context, config resourceConfig, enc *jsontext.Encoder, client net.Conn, log io.Writer, request localDaemonRequest, task *daemonResourceTask) error {
	n := *config.Network
	if err := n.validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dec := jsontext.NewDecoder(io.LimitReader(client, daemonBodyLimit))
	commit := awaitResourceCommit(dec, cancel)
	service := &resourceService{record: config.record(), auth: config.Auth, directory: request.Directory, log: log}
	connection, err := openNetworkAgent(ctx, n, service, request.Env)
	if err != nil {
		return err
	}
	defer connection.process.CloseAndWait()
	defer connection.mux.Close()
	go func() {
		_, _ = io.Copy(io.Discard, connection.control)
		cancel()
	}()

	device, err := tasks.attachNetworkHost(ctx, n.Host, networkDialer{mux: connection.mux})
	if err != nil {
		return err
	}
	defer device.Close()
	ipDirectory, err := prepareImportDirectory("net", n.Host)
	if err != nil {
		return err
	}
	service.record.HostIP = device.Addr().String()
	if err := os.WriteFile(filepath.Join(ipDirectory, "ip"), []byte(service.record.HostIP+"\n"), 0600); err != nil {
		return err
	}
	if err := tasks.handoffResource(ctx, client, enc, task, service.record, nil, commit, func() error {
		cancel()
		return nil
	}); err != nil {
		return err
	}
	<-device.Done()
	return nil
}

const networkAddressFile = "network-addresses.json"

func (tasks *daemonTasks) attachNetworkHost(ctx context.Context, host string, dialer dev.Dialer) (*dev.Session, error) {
	tasks.networkMu.Lock()
	defer tasks.networkMu.Unlock()

	subnet := os.Getenv("SSHO_TUN_SUBNET")
	if subnet == "" {
		subnet = dev.DefaultSubnet
	}
	prefix, err := netip.ParsePrefix(subnet)
	if err != nil || !prefix.Addr().Is4() || prefix != prefix.Masked() || prefix.Bits() > 30 {
		return nil, fmt.Errorf("SSHO_TUN_SUBNET must be a private IPv4 network with room for an adapter and a remote")
	}
	private := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16")}
	allowed := false
	for _, block := range private {
		allowed = allowed || (prefix.Bits() >= block.Bits() && block.Contains(prefix.Addr()))
	}
	if !allowed {
		return nil, fmt.Errorf("SSHO_TUN_SUBNET must fit within one private IPv4 address block")
	}
	root, err := stateDir("")
	if err != nil {
		return nil, err
	}
	path := filepath.Join(root, networkAddressFile)
	addresses := make(map[string]netip.Addr)
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, &addresses); err != nil {
			return nil, fmt.Errorf("read network address reservations: %w", err)
		}
		if addresses == nil {
			return nil, fmt.Errorf("network address reservations must be a JSON object")
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	key := prefix.String() + ":" + host
	address, reserved := addresses[key]
	if !reserved {
		used := make(map[netip.Addr]bool)
		for name, addr := range addresses {
			if strings.HasPrefix(name, prefix.String()+":") {
				used[addr] = true
			}
		}
		address = prefix.Addr().Next().Next()
		for prefix.Contains(address.Next()) && used[address] {
			address = address.Next()
		}
		if !prefix.Contains(address.Next()) {
			return nil, fmt.Errorf("no unreserved remote addresses in %s", prefix)
		}
	}
	session, err := tasks.network.Start(ctx, prefix, address, dialer)
	if err != nil {
		return nil, err
	}
	if !reserved {
		addresses[key] = address
		if err := writeStateJSON(path, addresses); err != nil {
			session.Close()
			return nil, err
		}
	}
	return session, nil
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
		err = reply.peerError("network service")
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

var _ dev.Dialer = networkDialer{}
var _ net.PacketConn = (*sshUDPConn)(nil)
