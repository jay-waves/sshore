//go:build windows && amd64

package tun

import (
	"net"
	"net/netip"
	"slices"

	"github.com/jay-waves/sshore/internal/tun/packetqueue"
)

type udpReply struct {
	meta divertDatagram
	data []byte
}

// Pin a flow to one sender for its lifetime. Independent calls to WinDivert
// can overlap without reordering replies or sharing batch scratch space.
type udpReplySender struct {
	batch      packetqueue.Batch[udpReply]
	sendBuffer []byte
	sendMeta   [divertBatchSize]divertDatagram
}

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
	sender := &c.senders[c.nextSender%uint32(len(c.senders))]
	if !s.startWorker(func() {
		req := packetqueue.Request[udpReply]{Value: udpReply{meta: m}}
		send := func(reqs []*packetqueue.Request[udpReply]) { sender.sendReplies(c, reqs) }
		s.relayUDP(dst, q.C, udpHeadroom, func(data []byte) error {
			req.Value.data = data
			req.Value.meta.size = uint32(len(data) - udpHeadroom)
			return sender.batch.Write(&req, send)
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

func (s *udpReplySender) sendReplies(c *windowsTunnel, reqs []*packetqueue.Request[udpReply]) {
	// Batch.Write serializes senders and keeps each read buffer borrowed
	// until the native call returns. WinDivert requires contiguous batches.
	meta := s.sendMeta[:len(reqs)]
	data := reqs[0].Value.data
	if len(reqs) == 1 {
		meta[0] = reqs[0].Value.meta
	} else {
		total := 0
		for i, r := range reqs {
			meta[i] = r.Value.meta
			total += len(r.Value.data)
		}
		data = slices.Grow(s.sendBuffer[:0], total)
		for _, r := range reqs {
			data = append(data, r.Value.data...)
		}
		s.sendBuffer = data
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
