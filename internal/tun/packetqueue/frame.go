package packetqueue

import (
	"sync"

	"github.com/jay-waves/sshore/internal/ssh"
)

// Frame owns the payload until the synchronous stream write returns.
type Frame struct {
	Packet *ssh.DatagramPacket
	Size   int
}

var small = sync.Pool{New: func() any { return &Frame{Packet: ssh.NewDatagramPacket(2048)} }}

func (f *Frame) Release() {
	if len(f.Packet.Payload()) == 2048 {
		small.Put(f)
	}
}

func Enqueue(q Queue[*Frame], payload []byte) {
	if len(q.C) == cap(q.C) {
		return
	}
	var f *Frame
	if len(payload) <= 2048 {
		f = small.Get().(*Frame)
	} else {
		f = &Frame{Packet: ssh.NewDatagramPacket(len(payload))}
	}
	f.Size = copy(f.Packet.Payload(), payload)
	if !q.Offer(f) {
		f.Release()
	}
}
