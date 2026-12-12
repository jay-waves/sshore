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

	linuxebpf "github.com/jay-waves/sshore/internal/tun/ebpf_linux"
)

type linuxTunnel struct {
	network *Network
	ctx     context.Context
	cancel  context.CancelFunc
	backend *linuxebpf.Backend
}

type packetConn struct {
	port               linuxebpf.PacketPort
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
	packet := linuxebpf.Packet{Dst: destination, Payload: append([]byte(nil), buf...)}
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

func newTunnel(n *Network) (Tunnel, bool, error) {
	return &linuxTunnel{network: n}, true, nil
}

// Start attaches one cgroup eBPF backend and adds the virtual address to its exact
// destination map without detaching the hook or interrupting existing flows.
func (c *linuxTunnel) Start(s *Session) error {
	if c.backend == nil {
		cgroup, err := userCgroupPath()
		if err != nil {
			return err
		}
		c.ctx, c.cancel = context.WithCancel(context.Background())
		c.backend = &linuxebpf.Backend{
			CgroupPath: cgroup,
			LowLatency: func(addr netip.Addr) bool {
				session := c.network.host(addr, ProtocolUDP)
				return session != nil && session.lowLatency
			},
			Address: "127.0.0.1:0",
		}
		flows, err := c.backend.Start(c.ctx)
		if err != nil {
			c.cancel()
			c.backend, c.cancel, c.ctx = nil, nil, nil
			return fmt.Errorf("attach Linux eBPF tunnel (ssho requires CAP_BPF and CAP_NET_ADMIN): %w", err)
		}
		go c.forward(c.ctx, flows)
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	return c.backend.UpdateDestination(s.host, uint8(s.protocol), true)
}

func (c *linuxTunnel) forward(runCtx context.Context, flows <-chan linuxebpf.Flow) {
	for flow := range flows {
		if flow.Proto == linuxebpf.DestinationUDP && flow.Packets != nil {
			session := c.network.host(flow.OrigDst.Addr(), ProtocolUDP)
			if session == nil || !session.startWorker(func() { session.relayUDP(packetConn{flow.Packets, flow.OrigDst}, flow.OrigDst) }) {
				_ = flow.Packets.Close()
			}
			continue
		}
		if flow.Proto != linuxebpf.DestinationTCP || flow.Conn == nil {
			if flow.Conn != nil {
				_ = flow.Conn.Close()
			}
			if flow.Packets != nil {
				_ = flow.Packets.Close()
			}
			continue
		}
		session := c.network.host(flow.OrigDst.Addr(), ProtocolTCP)
		if session == nil || !session.startWorker(func() { session.relayTCP(flow.Conn, flow.OrigDst) }) {
			_ = flow.Conn.Close()
		}
	}
	if runCtx.Err() == nil {
		log.Print("Linux eBPF flow stream stopped unexpectedly")
		c.network.mu.Lock()
		c.network.failed = true
		for _, session := range c.network.hosts {
			session.cancel()
		}
		c.network.mu.Unlock()
	}
}

// Release removes this host's exact protocol destinations from the shared maps.
func (c *linuxTunnel) Release(session *Session) {
	if err := c.backend.UpdateDestination(session.host, uint8(session.protocol), false); err != nil {
		log.Printf("remove Linux eBPF destination %s: %v", session.host, err)
	}
}

func (c *linuxTunnel) Close() {
	if c.cancel != nil {
		c.cancel()
	}
	if c.backend != nil {
		if err := c.backend.Close(); err != nil {
			log.Printf("close Linux eBPF tunnel: %v", err)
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
