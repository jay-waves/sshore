//go:build windows && amd64

package tun

import (
	"net"

	"github.com/jay-waves/sshore/internal/tun/packetqueue"
)

type udpMapping struct {
	packets packetqueue.Queue[*packetqueue.Frame]
}

type udpReply struct {
	meta divertDatagram
	data []byte
}

func (c *windowsTunnel) queueUDP(s *Session, key divertTuple, m divertDatagram, payload []byte) {
	c.mu.Lock()
	flow := c.udp[key]
	if flow == nil {
		if len(c.udp) >= divertFlowLimit {
			c.mu.Unlock()
			return
		}
		flow = &udpMapping{packets: packetqueue.New[*packetqueue.Frame](128, s.lowLatency)}
		if !s.startWorker(func() {
			defer func() { c.mu.Lock(); delete(c.udp, key); c.mu.Unlock() }()
			req := packetqueue.Request[udpReply]{Value: udpReply{meta: m}}
			s.relayUDP(key.dst, flow.packets.C, func(data []byte) error {
				req.Value.data = data
				req.Value.meta.size = uint32(len(data))
				return c.batch.Write(&req, c.sendReplies)
			})
		}) {
			c.mu.Unlock()
			return
		}
		c.udp[key] = flow
	}
	c.mu.Unlock()
	packetqueue.Enqueue(flow.packets, payload)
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
