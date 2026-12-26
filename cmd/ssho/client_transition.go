package main

import (
	"context"

	"time"

	"github.com/jay-waves/sshore/internal/term"
)

const detachTimeout = 5 * time.Second

// Only the attachment event loop changes this state. A pending reply can propose
// a destination. It becomes a departure only when its ordered input marker fits
// in the queue, and becomes the next session only on a confirmed detach.
type clientTransition struct {
	pending     clientReply
	departure   *clientDeparture
	inputClosed bool
}

type clientReply struct {
	kind    string
	timeout <-chan time.Time
	done    <-chan lookupResult
}

type lookupResult struct {
	targetReply
	output string
	err    error
}

func (r *clientReply) take() clientReply {
	old := *r
	*r = clientReply{}
	return old
}

// Each lookup owns its reply channel. Leaving the console drops late replies.
func (r *clientReply) start(ctx context.Context, kind string, query func(context.Context, *lookupResult) error) {
	done := make(chan lookupResult, 1)
	*r = clientReply{kind: kind, done: done}
	go func() {
		ctx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		var result lookupResult
		result.err = query(ctx, &result)
		done <- result
	}()
}

type clientDeparture struct {
	sent          bool
	ttl           time.Duration
	byDaemon      bool // The daemon already pinned the session before requesting detach.
	inputOffset   <-chan uint64
	replyDeadline <-chan time.Time
	next          *sessionSwitch
}

func (d *clientDeparture) reserveTree() bool {
	return !d.byDaemon && d.next != nil
}

func (d *clientDeparture) message() detachRequest {
	if d.byDaemon || d.reserveTree() {
		return detachRequest{Header: Header{Type: "detach"}, Switch: true}
	}
	return detachRequest{Header: Header{Type: "detach"}, TTLNanos: d.ttl.Nanoseconds()}
}

func (t *clientTransition) idle() bool {
	return t.departure == nil && t.pending.kind == ""
}

// A lookup is interruptible even before it has a destination to notify.
func (t *clientTransition) pendingSwitch() (target *sessionSwitch, interruptible bool) {
	if t.departure != nil {
		return t.departure.next, t.departure.next != nil
	}
	return nil, t.pending.kind != ""
}

func (t *clientTransition) awaitingDetach() bool {
	return t.departure != nil && t.departure.sent
}

func (t *clientTransition) queueDetach(q *clientInputQueue, keys []term.KeyEvent, d *clientDeparture) bool {
	if t.departure != nil {
		return false
	}
	// The writer can finish after a failed detach has already been retried.
	// Each attempt receives one offset on its own buffered channel.
	written := make(chan uint64, 1)
	if !q.offer(keys, written) {
		return false
	}
	t.pending.take()
	d.inputOffset = written
	d.replyDeadline = time.After(detachTimeout)
	t.departure = d
	return true
}

func (t *clientTransition) switchTo(q *clientInputQueue, next *sessionSwitch) bool {
	return t.idle() && t.queueDetach(q, nil, &clientDeparture{next: next})
}

func (t *clientTransition) returnToSource(q *clientInputQueue, source options) bool {
	source.command, source.recovering = "attach", true
	back := &sessionSwitch{to: source}
	if t.departure == nil {
		return t.queueDetach(q, nil, &clientDeparture{next: back})
	}
	t.pending.take()
	t.departure.next = back
	return true
}

func (t *clientTransition) inputBarrier(offset uint64) inputBarrier {
	t.departure.inputOffset = nil
	return inputBarrier{Header{Type: "input_barrier"}, offset}
}

type detachEvent uint8

const (
	inputAcknowledged detachEvent = iota
	inputWriteFailed
	detachDeadlineExpired
	daemonRequestedDetach
	pinRejected
)

type detachAction uint8

const (
	waitForDetachEvent detachAction = iota
	writeDetach
	writeDetachWithWarning
	waitForTerminalExit
	detachUnconfirmed
)

func (t *clientTransition) advance(event detachEvent) detachAction {
	d := t.departure
	switch event {
	case daemonRequestedDetach:
		t.pending.take()
		if d == nil {
			t.departure = &clientDeparture{byDaemon: true}
			return writeDetach
		}
		d.byDaemon = true
	case inputAcknowledged:
		if d != nil && d.inputOffset == nil && !d.sent {
			return writeDetach
		}
	case inputWriteFailed:
		t.inputClosed = true
		if d == nil {
			return waitForTerminalExit
		}
		if !d.sent {
			return writeDetachWithWarning
		}
	case pinRejected:
		if t.awaitingDetach() {
			t.departure = nil
			if t.inputClosed {
				return waitForTerminalExit
			}
		}
	case detachDeadlineExpired:
		if t.awaitingDetach() {
			return detachUnconfirmed
		}
		if d != nil {
			return writeDetachWithWarning
		}
	}
	return waitForDetachEvent
}

// Start the reply budget after the reservation and control write succeed.
func (t *clientTransition) detachSent() {
	d := t.departure
	d.sent = true
	d.replyDeadline = time.After(detachTimeout)
	d.inputOffset = nil
}

func (t *clientTransition) detached(source options) *sessionSwitch {
	if !t.awaitingDetach() {
		return nil
	}
	d := t.departure
	if next := d.next; next != nil {
		next.from = source
		if source.hold != nil {
			// Recovery reuses the old reservation. A new target enters its tree by key.
			if next.to.recovering {
				next.to.hold = source.hold
			} else {
				next.to.fromTree = source.hold.treeKey
			}
		}
		return next
	}
	return nil
}
