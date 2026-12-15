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

const SmallSize = 2048

var small = sync.Pool{New: func() any { return &Frame{Packet: ssh.NewDatagramPacket(SmallSize)} }}

func (f *Frame) Release() {
	if len(f.Packet.Payload()) == SmallSize {
		small.Put(f)
	}
}

// Acquire returns a frame with room for at least size bytes. The producer
// sets Size before handing ownership to the queue.
func Acquire(size int) *Frame {
	if size <= SmallSize {
		return small.Get().(*Frame)
	}
	return &Frame{Packet: ssh.NewDatagramPacket(size)}
}

func Enqueue(q Queue[*Frame], payload []byte) {
	if len(q.C) == cap(q.C) {
		return
	}
	f := Acquire(len(payload))
	f.Size = copy(f.Packet.Payload(), payload)
	if !q.Offer(f) {
		f.Release()
	}
}
