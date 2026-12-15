//go:build windows && amd64

package tun

import (
	"net"
	"net/netip"

	"github.com/jay-waves/sshore/internal/tun/packetqueue"
)

type udpReply struct {
	meta divertDatagram
	data []byte
}

func (c *windowsTunnel) queueUDP(m divertDatagram, payload []byte) {
	key := m.divertTuple
	c.mu.Lock()
	q, ok := c.udp[key]
	if !ok {
		dst := netip.AddrPortFrom(netip.AddrFrom4(key.dst), key.dport)
		s := c.network.host(dst.Addr(), ProtocolUDP)
		if s == nil || s.ctx.Err() != nil || len(c.udp) >= divertFlowLimit {
			c.mu.Unlock()
			return
		}
		q = packetqueue.New[*packetqueue.Frame](128, s.lowLatency)
		if !s.startWorker(func() {
			defer func() { c.mu.Lock(); delete(c.udp, key); c.mu.Unlock() }()
			req := packetqueue.Request[udpReply]{Value: udpReply{meta: m}}
			s.relayUDP(dst, q.C, func(data []byte) error {
				req.Value.data = data
				req.Value.meta.size = uint32(len(data))
				return c.batch.Write(&req, c.sendReplies)
			})
		}) {
			c.mu.Unlock()
			return
		}
		c.udp[key] = q
	}
	c.mu.Unlock()
	packetqueue.Enqueue(q, payload)
}

func (c *windowsTunnel) sendReplies(reqs []*packetqueue.Request[udpReply]) {
	var meta [divertBatchSize]divertDatagram
	data := c.sendBuffer[:0]
	for i, r := range reqs {
		meta[i] = r.Value.meta
		data = append(data, make([]byte, 28)...)
		data = append(data, r.Value.data...)
	}
	c.sendBuffer = data
	c.mu.RLock()
	var err error = net.ErrClosed
	if c.driver != nil {
		err = c.driver.replies(data, meta[:len(reqs)])
	}
	c.mu.RUnlock()
	for _, r := range reqs {
		r.Err = err
	}
}
