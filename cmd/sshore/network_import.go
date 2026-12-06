package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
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
	IP   string
	SSH  []string
}

func networkAddress(host string) (local, remote netip.Addr, name string) {
	hash := sha256.Sum256([]byte(host))
	index := binary.BigEndian.Uint32(hash[:4]) & ((1 << 20) - 1)
	base := netip.MustParseAddr("100.96.0.0").As4()
	value := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
	value += index * 2
	local = netip.AddrFrom4([4]byte{byte(value >> 24), byte(value >> 16), byte(value >> 8), byte(value)})
	value++
	remote = netip.AddrFrom4([4]byte{byte(value >> 24), byte(value >> 16), byte(value >> 8), byte(value)})
	name = fmt.Sprintf("ssho-%x", hash[:4])
	return local, remote, name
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

func networkImportDirectory(host string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	directory := filepath.Join(home, ".sshore", "net", host)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return "", err
	}
	return directory, nil
}

func startNetworkImport(host string, sshArgs []string) (int, error) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		return 2, usage("network import is supported on Linux and Windows")
	}
	if err := validateHostOperand("import", host); err != nil {
		return 2, err
	}
	_, remoteIP, _ := networkAddress(host)
	directory, err := networkImportDirectory(host)
	if err != nil {
		return 1, err
	}
	ipFile := filepath.Join(directory, "ip")
	if err := os.WriteFile(ipFile, []byte(remoteIP.String()+"\n"), 0600); err != nil {
		return 1, err
	}
	config := networkConfig{Host: host, Name: networkResourceName(host), IP: remoteIP.String(), SSH: sshArgs}
	if err := startResources(context.Background(), []resourceConfig{{Network: &config}}, reportResourceStartup); err != nil {
		_ = os.Remove(ipFile)
		return 1, fmt.Errorf("import network %s: %w", host, err)
	}
	fmt.Fprintln(os.Stdout, remoteIP)
	return 0, nil
}

func (n networkConfig) validate() error {
	if err := validSession(n.Name); err != nil {
		return err
	}
	if err := validSSHDestination(n.Host); err != nil {
		return err
	}
	ip, err := netip.ParseAddr(n.IP)
	if err != nil || !ip.Is4() {
		return fmt.Errorf("invalid imported host address %q", n.IP)
	}
	return nil
}

func runNetworkWorker(parent context.Context, config resourceConfig, read func(any) error, publish func(resourceStartup) error, stopped func() error) error {
	n := *config.Network
	if err := n.validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := make(chan struct{})
	go func() {
		var action string
		if err := read(&action); err == nil && action == "kill" {
			close(stop)
			return
		}
		cancel()
	}()

	directory, err := os.Getwd()
	if err != nil {
		return err
	}
	service := &resourceService{record: config.record(), auth: config.Auth, directory: directory}
	localIP, hostIP, tunName := networkAddress(n.Host)
	if hostIP.String() != n.IP {
		return fmt.Errorf("network address mismatch for %s", n.Host)
	}
	connection, err := openNetworkAgent(ctx, n, service, true)
	if err != nil {
		return err
	}
	defer connection.mux.Close()
	defer connection.process.CloseAndWait()
	go func() {
		_, _ = io.Copy(io.Discard, connection.control)
		cancel()
	}()

	device, err := dev.Start(ctx, tunName, localIP, networkDialer{mux: connection.mux})
	if err != nil {
		return err
	}
	defer device.Close()
	if err := device.AddHost(hostIP); err != nil {
		return err
	}
	service.record.HostIP = hostIP.String()
	if err := publish(resourceStartup{resourceRecord: service.record}); err != nil {
		return err
	}
	select {
	case <-stop:
		cancel()
		if err := device.Close(); err != nil {
			return err
		}
		return stopped()
	case <-ctx.Done():
		return nil
	}
}

type networkAgentConnection struct {
	process *sshio.Process
	mux     *sshio.StreamMux
	control sshio.Stream
}

func openNetworkAgent(ctx context.Context, config networkConfig, service *resourceService, initial bool) (*networkAgentConnection, error) {
	var auth *sshAuthEndpoint
	connection := remoteService(sshio.Options{
		Host: config.Host, Args: config.SSH, Environment: os.Environ(), Directory: service.directory,
		RequireKnownHost: !initial,
	}, remoteServiceRequest{Operation: "network-agent", onHost: service.observePeer})
	if initial {
		auth = service.auth
		connection.Confirm, connection.Secret = auth.callbacks()
	}
	process, err := sshio.Start(ctx, withSSHDiagnostics(connection, os.Stderr, auth), os.Stderr)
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
