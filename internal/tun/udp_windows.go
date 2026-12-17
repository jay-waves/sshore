//go:build integration && windows && amd64

package tun

import (
	"net"
	"net/netip"

	"github.com/jay-waves/sshore/internal/tun/packetqueue"
)

func (c *windowsTunnel) queueUDP(run []divertDatagram, buf []byte) {
	q := c.queueFor(run[0])
	if q.C == nil {
		return
	}
	for i := range run {
		d := &run[i]
		packetqueue.Enqueue(q, buf[d.offset:d.offset+d.size])
	}
}

type udpQueue = packetqueue.Queue[*packetqueue.Frame]

func (c *windowsTunnel) queueFor(m divertDatagram) udpQueue {
	c.udpMu.Lock()
	defer c.udpMu.Unlock()
	key := m.divertTuple
	if q, ok := c.udp[key]; ok {
		return q
	}
	dst := netip.AddrPortFrom(netip.AddrFrom4(key.dst), key.dport)
	s := c.network.host(dst.Addr(), ProtocolUDP)
	if s == nil || s.ctx.Err() != nil || len(c.udp) >= divertFlowLimit {
		return udpQueue{}
	}
	q := packetqueue.New[*packetqueue.Frame](128, s.lowLatency)
	lane := c.nextSender % uint32(len(c.senders))
	if !s.startWorker(func() {
		req := packetqueue.Request[divertDatagram]{Route: m}
		send := func(batch []*packetqueue.Request[divertDatagram]) error {
			c.mu.RLock()
			defer c.mu.RUnlock()
			if c.driver == nil {
				return net.ErrClosed
			}
			return c.driver.replies(c.routes, lane, batch)
		}
		s.relayUDP(dst, q.C, udpHeadroom, func(data []byte) error {
			return c.senders[lane].Write(&req, data, send)
		})
		c.udpMu.Lock()
		delete(c.udp, key)
		c.udpMu.Unlock()
	}) {
		return udpQueue{}
	}
	c.nextSender++
	c.udp[key] = q
	return q
}
