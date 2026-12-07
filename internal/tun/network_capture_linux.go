//go:build linux

package tun

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/bojieli/tunless"
	linuxebpf "github.com/jay-waves/sshore/internal/tun/ebpf_linux"
)

type linuxNetworkCapture struct {
	network *Network
	ctx     context.Context
	cancel  context.CancelFunc
	backend *linuxebpf.Backend
}

type packetConn struct {
	port               tunless.PacketPort
	defaultDestination netip.AddrPort
}

func (p packetConn) ReadFrom(buf []byte) (int, net.Addr, error) {
	packet, err := p.port.ReadPacket(context.Background())
	if err != nil {
		return 0, nil, err
	}
	return copy(buf, packet.Payload), net.UDPAddrFromAddrPort(packet.Dst), nil
}
func (p packetConn) WriteTo(buf []byte, addr net.Addr) (int, error) {
	destination := p.defaultDestination
	if addr != nil {
		udp, ok := addr.(*net.UDPAddr)
		if !ok {
			return 0, fmt.Errorf("invalid UDP destination %T", addr)
		}
		dst, ok := netip.AddrFromSlice(udp.IP)
		if !ok {
			return 0, fmt.Errorf("invalid UDP destination %v", addr)
		}
		destination = netip.AddrPortFrom(dst, uint16(udp.Port))
	}
	packet := tunless.Packet{Dst: destination, Payload: append([]byte(nil), buf...)}
	if err := p.port.WritePacket(context.Background(), packet); err != nil {
		return 0, err
	}
	return len(buf), nil
}
func (p packetConn) Close() error                   { return p.port.Close() }
func (packetConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (packetConn) SetDeadline(time.Time) error      { return nil }
func (packetConn) SetReadDeadline(time.Time) error  { return nil }
func (packetConn) SetWriteDeadline(time.Time) error { return nil }

func newNetworkCapture(n *Network) (networkCapture, bool, error) {
	return &linuxNetworkCapture{network: n}, true, nil
}

// Start attaches one cgroup eBPF backend and adds the SSH peer to its exact
// destination map without detaching the hook or interrupting existing flows.
func (c *linuxNetworkCapture) Start(parent context.Context, addr netip.Addr, sshPort uint16, protocol Protocol, dialer Dialer, reverse bool) (*Session, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if c.backend == nil {
		cgroup, err := userCgroupPath()
		if err != nil {
			return nil, err
		}
		c.ctx, c.cancel = context.WithCancel(context.Background())
		c.backend = &linuxebpf.Backend{
			CgroupPath: cgroup,
			Address:    "127.0.0.1:0",
			Filter:     tunless.Filter{},
		}
		flows, err := c.backend.Start(c.ctx)
		if err != nil {
			c.cancel()
			c.backend, c.cancel, c.ctx = nil, nil, nil
			return nil, fmt.Errorf("attach Linux eBPF capture (run with sudo or delegate CAP_BPF and CAP_NET_ADMIN): %w", err)
		}
		go c.forward(c.ctx, flows)
	}
	ctx, cancel := context.WithCancel(parent)
	session := &Session{
		network: c.network, capture: c, dialer: dialer,
		ctx: ctx, cancel: cancel, host: addr, sshPort: sshPort, protocol: protocol, reverse: reverse,
	}
	c.network.hostsMu.Lock()
	if c.network.hosts == nil {
		c.network.hosts = make(map[netip.Addr]*Session)
	}
	c.network.hosts[addr] = session
	c.network.hostsMu.Unlock()
	rollback := func() {
		cancel()
		c.network.hostsMu.Lock()
		delete(c.network.hosts, addr)
		c.network.hostsMu.Unlock()
		if protocol&ProtocolTCP != 0 {
			if !reverse {
				_ = c.backend.UpdateSSHPort(addr, sshPort, false)
			}
			_ = c.backend.UpdateDestination(addr, linuxebpf.DestinationTCP, false)
		}
		if protocol&ProtocolUDP != 0 {
			_ = c.backend.UpdateDestination(addr, linuxebpf.DestinationUDP, false)
		}
	}
	if protocol&ProtocolTCP != 0 {
		if !reverse {
			if err := c.backend.UpdateSSHPort(addr, sshPort, true); err != nil {
				rollback()
				return nil, fmt.Errorf("exempt SSH control port %d: %w", sshPort, err)
			}
		}
		if err := c.backend.UpdateDestination(addr, linuxebpf.DestinationTCP, true); err != nil {
			rollback()
			return nil, err
		}
	}
	if protocol&ProtocolUDP != 0 {
		if err := c.backend.UpdateDestination(addr, linuxebpf.DestinationUDP, true); err != nil {
			rollback()
			return nil, fmt.Errorf("enable UDP destination %s: %w", addr, err)
		}
	}
	if err := parent.Err(); err != nil {
		rollback()
		return nil, err
	}
	return session, nil
}

func (c *linuxNetworkCapture) forward(runCtx context.Context, flows <-chan tunless.Flow) {
	for flow := range flows {
		if flow.Proto == tunless.UDP && flow.Packets != nil {
			c.network.hostsMu.RLock()
			session := c.network.hosts[flow.OrigDst.Addr()]
			c.network.hostsMu.RUnlock()
			if session == nil || session.protocol&ProtocolUDP == 0 || !session.startWorker(func() { session.relayUDP(packetConn{flow.Packets, flow.OrigDst}, flow.OrigDst) }) {
				_ = flow.Packets.Close()
			}
			continue
		}
		if flow.Proto != tunless.TCP || flow.Conn == nil {
			if flow.Conn != nil {
				_ = flow.Conn.Close()
			}
			if flow.Packets != nil {
				_ = flow.Packets.Close()
			}
			continue
		}
		c.network.hostsMu.RLock()
		session := c.network.hosts[flow.OrigDst.Addr()]
		c.network.hostsMu.RUnlock()
		if session == nil || session.protocol&ProtocolTCP == 0 || !session.startWorker(func() { session.relayTCP(flow.Conn, flow.OrigDst) }) {
			_ = flow.Conn.Close()
		}
	}
	if runCtx.Err() == nil {
		log.Print("Linux eBPF flow stream stopped unexpectedly")
		c.network.mu.Lock()
		c.network.failed = true
		c.network.hostsMu.RLock()
		for _, session := range c.network.hosts {
			session.cancel()
		}
		c.network.hostsMu.RUnlock()
		c.network.mu.Unlock()
	}
}

// Release removes this host's exact protocol destinations from the shared maps.
func (c *linuxNetworkCapture) Release(session *Session) {
	if session.protocol&ProtocolTCP != 0 && c.backend != nil {
		if !session.reverse {
			if err := c.backend.UpdateSSHPort(session.host, session.sshPort, false); err != nil {
				log.Printf("remove Linux eBPF SSH port exemption %s:%d: %v", session.host, session.sshPort, err)
			}
		}
		if err := c.backend.UpdateDestination(session.host, linuxebpf.DestinationTCP, false); err != nil {
			log.Printf("remove Linux eBPF TCP destination %s: %v", session.host, err)
		}
	}
	if session.protocol&ProtocolUDP != 0 && c.backend != nil {
		if err := c.backend.UpdateDestination(session.host, linuxebpf.DestinationUDP, false); err != nil {
			log.Printf("remove Linux eBPF UDP destination %s: %v", session.host, err)
		}
	}
}

func (c *linuxNetworkCapture) Close() {
	if c.cancel != nil {
		c.cancel()
	}
	if c.backend != nil {
		if err := c.backend.Close(); err != nil {
			log.Printf("close Linux eBPF capture: %v", err)
		}
	}
	c.backend, c.ctx, c.cancel = nil, nil, nil
}

func userCgroupPath() (string, error) {
	uid := os.Getenv("SUDO_UID")
	if uid == "" {
		uid = strconv.Itoa(os.Getuid())
	}
	if _, err := strconv.ParseUint(uid, 10, 32); err != nil {
		return "", fmt.Errorf("invalid SUDO_UID %q", uid)
	}
	path := filepath.Join("/sys/fs/cgroup/user.slice", "user-"+uid+".slice")
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		return "", fmt.Errorf("cannot find the cgroup v2 user scope %s", path)
	}
	return path, nil
}
