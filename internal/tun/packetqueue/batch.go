package packetqueue

import "sync"

// Batch combines concurrent synchronous writes without a timer or a worker.
// Each flow submits one borrowed buffer and waits until its write completes.
// The first writer takes the pending requests, including those queued while
// the previous system call was in progress.
type Batch[T any] struct {
	mu, writer sync.Mutex
	pending    []*Request[T]
	spare      []*Request[T]
}

type Request[T any] struct {
	Value T
	Err   error
	done  bool
}

func (b *Batch[T]) Write(r *Request[T], send func([]*Request[T])) error {
	r.done = false
	r.Err = nil
	b.mu.Lock()
	b.pending = append(b.pending, r)
	b.mu.Unlock()
	b.writer.Lock()
	defer b.writer.Unlock()
	if !r.done {
		b.mu.Lock()
		list := b.pending
		b.pending = b.spare
		b.mu.Unlock()
		for i := 0; i < len(list); i += 64 {
			group := list[i:min(i+64, len(list))]
			send(group)
			for _, req := range group {
				req.done = true
			}
		}
		clear(list)
		b.spare = list[:0]
	}
	return r.Err
}
