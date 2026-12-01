package main

import (
	"errors"
	"time"

	"github.com/jay-waves/sshore/internal/term"
)

const detachTimeout = 5 * time.Second

// Only the attachment event loop changes this state. A pending reply can propose
// a destination. It becomes a departure only when its ordered input marker fits
// in the queue, and becomes the next session only on a confirmed detach.
type clientTransition struct {
	pending        clientReply
	departure      *clientDeparture
	inputOffset    <-chan uint64
	detachDeadline <-chan time.Time
	inputClosed    bool
}

type clientReply struct {
	kind, id string
	handoff  *sessionSwitch
	approval *requestRecord
	deadline time.Time
	timeout  <-chan time.Time
}

func (r *clientReply) await(kind, id string, delay time.Duration) {
	deadline := time.Now().Add(delay)
	*r = clientReply{kind: kind, id: id, deadline: deadline, timeout: time.After(time.Until(deadline))}
}

func (r *clientReply) take() clientReply {
	reply := *r
	*r = clientReply{}
	return reply
}

func (r *clientReply) matches(kind, id string) bool {
	return r.kind == kind && r.id == id && time.Now().Before(r.deadline)
}

func (r *clientReply) received(kind, id string) bool {
	if !r.matches(kind, id) {
		return false
	}
	r.take()
	return true
}

type clientDeparture struct {
	sent     bool
	ttlNanos int64
	byDaemon bool // The daemon already pinned the session before requesting detach.
	next     *sessionSwitch
	approval *requestRecord
}

func (d *clientDeparture) reserveTree() bool {
	return !d.byDaemon && (d.next != nil || d.approval != nil)
}

func (d *clientDeparture) message() message {
	if d.byDaemon || d.reserveTree() {
		return message{Type: "detach", Action: "switch"}
	}
	return message{Type: "detach", TTLNanos: d.ttlNanos}
}

func (t *clientTransition) idle() bool {
	return t.departure == nil && t.pending.kind == ""
}

// A lookup is interruptible even before it has a destination to notify.
func (t *clientTransition) pendingSwitch() (target *sessionSwitch, interruptible bool) {
	if t.departure != nil {
		return t.departure.next, t.departure.next != nil
	}
	return t.pending.handoff, t.pending.kind != "" && t.pending.approval == nil
}

func (t *clientTransition) awaitingDetach() bool {
	return t.departure != nil && t.departure.sent
}

func (t *clientTransition) queueDetach(q clientInputQueue, keys []term.KeyEvent, d *clientDeparture) bool {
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
	t.departure, t.inputOffset = d, written
	t.detachDeadline = time.After(detachTimeout)
	return true
}

func (t *clientTransition) switchTo(q clientInputQueue, next *sessionSwitch) bool {
	return t.idle() && t.queueDetach(q, nil, &clientDeparture{next: next})
}

func (t *clientTransition) commitHandoff(q clientInputQueue, token string) (*sessionSwitch, error) {
	r := &t.pending
	if !r.matches("handoff", token) {
		return nil, nil
	}
	target := r.take().handoff
	if t.departure != nil {
		return target, errors.New("remote handoff interrupted by session switch")
	}
	if !t.switchTo(q, target) {
		return target, errors.New("remote handoff failed: terminal input queue is busy")
	}
	return nil, nil
}

func (t *clientTransition) acknowledgeApproval(q clientInputQueue, token string) error {
	if !t.pending.matches("approval", token) || t.departure != nil {
		return nil
	}
	if !t.queueDetach(q, nil, &clientDeparture{approval: t.pending.approval}) {
		return errors.New("terminal input queue is busy; request the operation again")
	}
	return nil
}

func (t *clientTransition) returnToSource(q clientInputQueue, source options) bool {
	source.command, source.recovering = "attach", true
	back := &sessionSwitch{to: source}
	if t.departure == nil {
		return t.queueDetach(q, nil, &clientDeparture{next: back})
	}
	t.pending.take()
	t.departure.next = back
	return true
}

func (t *clientTransition) inputBarrier(offset uint64) message {
	t.inputOffset = nil
	return message{Type: "input_barrier", TerminalOffset: offset}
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
		// A closed console cannot consume a late lookup. Keep a prepared handoff
		// until commit or expiry so its requester can still receive the result.
		if t.pending.handoff == nil {
			t.pending.take()
		}
		if d == nil {
			t.departure = &clientDeparture{byDaemon: true}
			return writeDetach
		}
		d.byDaemon = true
	case inputAcknowledged:
		if d != nil && t.inputOffset == nil && !d.sent {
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
			t.departure, t.detachDeadline = nil, nil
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
	t.departure.sent = true
	t.inputOffset = nil
	t.detachDeadline = time.After(detachTimeout)
}

func (t *clientTransition) detached(source options) error {
	if !t.awaitingDetach() {
		return nil
	}
	d := t.departure
	if d.approval != nil {
		return &localApproval{request: *d.approval, source: source}
	}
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
