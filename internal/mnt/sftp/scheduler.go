package sftp

import (
	"container/list"
	"context"
	"errors"
	"io"
	"io/fs"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/mnt"
	sftp "github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

const (
	mountMetadata = iota
	mountData
)

const initialDataWindow = 8

var errMountRequestQueueTimeout = errors.New("SFTP request timed out waiting for a send slot")

// OpenClient applies the mount's packet guard, request scheduler and SFTP options.
func OpenClient(ctx context.Context, stream io.ReadWriteCloser, queueTimeout time.Duration, opts ...sftp.ClientOption) (*sftp.Client, error) {
	return openMountClient(ctx, mnt.NewSFTPWire(stream, false), queueTimeout, opts...)
}

func openMountClient(ctx context.Context, wire io.ReadWriteCloser, timeout time.Duration, opts ...sftp.ClientOption) (*sftp.Client, error) {
	scheduler := &mountRequestScheduler{ctx: ctx, timeout: timeout}
	opts = append(opts, sftp.WithMaxDataLength(mnt.SFTPDataLength),
		sftp.WithMaxInflight(mnt.MountMetadataRequests+mnt.MountDataRequests),
		sftp.WithEndMarkers(),
		sftp.WithDispatchAdmission(scheduler.admit))
	return sftp.NewClientPipe(ctx, wire, wire, opts...)
}

type mountRequestScheduler struct {
	ctx     context.Context
	timeout time.Duration

	mu                    sync.Mutex
	queues                [2]list.List
	active                [2]int
	next                  int
	sending               bool
	dataWindow, completed int
}

func (s *mountRequestScheduler) admit(disconnected, cancelled <-chan struct{}, packet sshfx.PacketMarshaller) (sent, release func(), err error) {
	class := mountMetadata
	switch packet := packet.(type) {
	case *sshfx.ReadPacket:
		if packet.Length > mnt.MountSmallReadSize {
			class = mountData
		}
	case *sshfx.WritePacket:
		class = mountData
	}
	ready := make(chan struct{})
	s.mu.Lock()
	if class == mountMetadata {
		// Already dispatched replies cannot be overtaken on the SSH stream.
		// Drain excess work without cancelling or replaying it.
		s.dataWindow, s.completed = initialDataWindow, 0
	}
	entry := s.queues[class].PushBack(ready)
	s.grant()
	s.mu.Unlock()

	var deadline <-chan time.Time
	if s.timeout > 0 {
		timer := time.NewTimer(s.timeout)
		defer timer.Stop()
		deadline = timer.C
	}
	select {
	case <-s.ctx.Done():
		err = s.ctx.Err()
	case <-disconnected:
		err = sshfx.StatusConnectionLost
	case <-cancelled:
		err = fs.ErrClosed
	case <-deadline:
		err = errMountRequestQueueTimeout
	case <-ready:
		return func() {
				s.mu.Lock()
				defer s.mu.Unlock()
				s.sending = false
				s.grant()
			}, func() {
				s.mu.Lock()
				defer s.mu.Unlock()
				if class == mountData && s.active[mountMetadata] == 0 && s.dataWindow < mnt.MountDataRequests {
					// Count replies, not queued callers. A single large ReadAt
					// can dispatch its next block only after a slot opens.
					s.completed++
					if s.completed >= s.dataWindow {
						s.dataWindow = min(2*s.dataWindow, mnt.MountDataRequests)
						s.completed = 0
					}
				}
				s.active[class]--
				s.grant()
			}, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-ready:
		// Cancellation raced a grant, so this request owns both slots.
		s.sending = false
		s.active[class]--
	default:
		s.queues[class].Remove(entry)
	}
	s.grant()
	return nil, nil, err
}

// grant selects a single packet writer. Alternate between eligible queues
// and preserve arrival order within each queue.
func (s *mountRequestScheduler) grant() {
	if s.sending {
		return
	}
	for _, class := range [2]int{s.next, 1 - s.next} {
		queue := &s.queues[class]
		if queue.Len() == 0 {
			continue
		}
		limit := mnt.MountMetadataRequests
		if class == mountData {
			if s.dataWindow == 0 {
				s.dataWindow = initialDataWindow
			}
			limit = s.dataWindow
		}
		if s.active[class] >= limit {
			continue
		}
		s.active[class]++
		s.next = 1 - class
		s.sending = true
		close(queue.Remove(queue.Front()).(chan struct{}))
		return
	}
}
