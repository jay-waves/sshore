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

func (c *windowsTunnel) queueUDP(run []divertDatagram, buf []byte) {
	m := run[0]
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
			s.relayUDP(dst, q.C, udpHeadroom, func(data []byte) error {
				req.Value.data = data
				req.Value.meta.size = uint32(len(data) - udpHeadroom)
				return c.batch.Write(&req, c.sendReplies)
			})
		}) {
			c.mu.Unlock()
			return
		}
		c.udp[key] = q
	}
	c.mu.Unlock()
	for i := range run {
		d := &run[i]
		packetqueue.Enqueue(q, buf[d.offset:d.offset+d.size])
	}
}

func (c *windowsTunnel) sendReplies(reqs []*packetqueue.Request[udpReply]) {
	// Batch.Write serializes senders and keeps each read buffer borrowed
	// until the native call returns. WinDivert requires contiguous batches.
	meta := c.sendMeta[:len(reqs)]
	data := reqs[0].Value.data
	meta[0] = reqs[0].Value.meta
	if len(reqs) > 1 {
		data = c.sendBuffer[:0]
		for i, r := range reqs {
			meta[i] = r.Value.meta
			data = append(data, r.Value.data...)
		}
		c.sendBuffer = data
	}
	c.mu.RLock()
	var err error = net.ErrClosed
	if c.driver != nil {
		err = c.driver.replies(data, meta)
	}
	c.mu.RUnlock()
	for _, r := range reqs {
		r.Err = err
	}
}
