package linux

import (
	"net"
	"net/netip"
	"syscall"

	"github.com/jay-waves/sshore/internal/tun/packetqueue"
	"golang.org/x/net/ipv4"
)

// Mirrors udp_input in native/ebpf.c. The native call borrows the buffers
// only until recvmmsg returns. A zero relay marks a rejected message.
type udpInput struct {
	head        *byte
	tail        *[65507 - packetqueue.SmallSize]byte
	peer, relay [4]byte
	port, size  uint16
}

type receivedUDP struct {
	*udpInput
	frame *packetqueue.Frame
}

func (m receivedUDP) source() netip.AddrPort {
	return netip.AddrPortFrom(netip.AddrFrom4(m.peer), m.port)
}

func (p *packetPort) enqueue(run []receivedUDP) {
	for i := range run {
		if len(p.in.C) == cap(p.in.C) {
			return
		}
		m := &run[i]
		n := int(m.size)
		f := m.frame
		if n > packetqueue.SmallSize {
			f = packetqueue.Acquire(n)
			dst := f.Packet.Payload()
			copy(dst, m.frame.Packet.Payload())
			copy(dst[packetqueue.SmallSize:], m.tail[:n-packetqueue.SmallSize])
		} else {
			m.frame = nil // Transfer the receive buffer to the writer.
		}
		f.Size = n
		if !p.in.Offer(f) {
			f.Release()
		}
	}
}

func receiveUDP4(conn *net.UDPConn, deliver func([]receivedUDP)) error {
	_ = conn.SetReadBuffer(4 << 20)
	if err := ipv4.NewPacketConn(conn).SetControlMessage(ipv4.FlagDst, true); err != nil {
		return err
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	if err := loadNative(); err != nil {
		return err
	}
	var inputs [64]udpInput
	var packets [64]receivedUDP
	for i := range packets {
		packets[i].udpInput = &inputs[i]
	}
	size := 4
	var n int32
	read := func(fd uintptr) bool {
		n = native.receiveUDP(fd, &inputs[0], uintptr(size), packetqueue.SmallSize)
		return n != -int32(syscall.EAGAIN)
	}
	for {
		for i := range size {
			if inputs[i].tail == nil {
				inputs[i].tail = new([65507 - packetqueue.SmallSize]byte)
			}
			if packets[i].frame == nil {
				packets[i].frame = packetqueue.Acquire(0)
			}
			inputs[i].head = &packets[i].frame.Packet.Payload()[0]
		}
		if err := raw.Read(read); err != nil {
			return err
		}
		if n < 0 {
			return syscall.Errno(-n)
		}
		deliver(packets[:n])
		if int(n) == size {
			size = min(size*2, len(inputs))
		} else if int(n) <= size/4 {
			size = max(size/2, 4)
		}
	}
}
