//go:build windows && amd64

package tun

import (
	"context"
	"encoding/binary"
	"time"

	"github.com/jay-waves/sshore/internal/tun/packetqueue"
)

type udpMapping struct {
	packets packetqueue.Queue[[]byte]
}

func (c *windowsTunnel) queueUDP(s *Session, key divertTuple, address divertPacket, payload []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	flow := c.udp[key]
	if flow == nil {
		if len(c.udp) >= divertFlowLimit {
			return
		}
		flow = &udpMapping{packets: packetqueue.New[[]byte](128, s.lowLatency)}
		c.udp[key] = flow
		if !s.startWorker(func() { c.relayUDP(s, key, address, flow) }) {
			delete(c.udp, key)
			return
		}
	}
	if len(flow.packets.C) < cap(flow.packets.C) {
		flow.packets.Offer(append([]byte(nil), payload...))
	}
}

func (c *windowsTunnel) relayUDP(s *Session, key divertTuple, address divertPacket, flow *udpMapping) {
	defer func() { c.mu.Lock(); delete(c.udp, key); c.mu.Unlock() }()
	dial, cancel := context.WithTimeout(s.ctx, tcpConnectTimeout)
	remote, err := s.dialer.DialUDP(dial, key.dst)
	cancel()
	if err != nil {
		return
	}
	ctx, stop := context.WithCancel(s.ctx)
	defer stop()
	wake := context.AfterFunc(ctx, func() { _ = remote.SetDeadline(time.Now()) })
	defer wake()
	defer remote.Close()
	touch := func() { _ = remote.SetReadDeadline(time.Now().Add(udpIdleLimit)) }
	touch()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer stop()
		for {
			select {
			case <-ctx.Done():
				return
			case entry := <-flow.packets.C:
				if entry.Expired() {
					continue
				}
				payload := entry.Value
				_ = remote.SetWriteDeadline(time.Now().Add(tcpConnectTimeout))
				if _, err := remote.WriteTo(payload, nil); err != nil {
					return
				}
				touch()
			}
		}
	}()
	defer func() { stop(); <-done }()
	packet := make([]byte, 28+maxUDPPacket)
	packet[0], packet[8], packet[9] = 0x45, 64, 17
	rewriteIPv4(packet, 20, key.dst, key.src)
	address.rewrite = 1
	for {
		size, _, err := remote.ReadFrom(packet[28:])
		if err != nil {
			return
		}
		touch()
		binary.BigEndian.PutUint16(packet[2:], uint16(28+size))
		binary.BigEndian.PutUint16(packet[24:], uint16(8+size))
		c.mu.Lock()
		d := c.driver
		if d != nil {
			address.length = uint32(28 + size)
			err = d.send(packet[:28+size], []divertPacket{address})
		}
		c.mu.Unlock()
		if err != nil || d == nil {
			return
		}
	}
}
