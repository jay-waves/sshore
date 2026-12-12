// Package packetqueue bounds the datagrams waiting for a tunnel writer.
package packetqueue

import "time"

// Limit only local waiting time. A partial stream write cannot be discarded
// without corrupting the framing of every subsequent datagram.
const MaxDelay = 10 * time.Millisecond

type Entry[T any] struct {
	Value   T
	expires time.Time
}

func (e Entry[T]) Expired() bool {
	return !e.expires.IsZero() && time.Now().After(e.expires)
}

type Queue[T any] struct {
	C          chan Entry[T]
	lowLatency bool
}

func New[T any](capacity int, lowLatency bool) Queue[T] {
	if lowLatency {
		capacity = 16
	}
	return Queue[T]{make(chan Entry[T], capacity), lowLatency}
}

// Each flow has one producer. Never stall the shared capture loop for a
// congested destination. Preserve the oldest burst (including the handshake).
func (q Queue[T]) Offer(value T) bool {
	e := Entry[T]{Value: value}
	if q.lowLatency {
		e.expires = time.Now().Add(MaxDelay)
	}
	select {
	case q.C <- e:
		return true
	default:
		return false
	}
}
