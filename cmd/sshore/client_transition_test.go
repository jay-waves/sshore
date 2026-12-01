package main

import (
	"bytes"
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jay-waves/sshore/internal/term"
)

func TestDetachWaitsSeparatelyForInputAndForTheDaemon(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var session clientTransition
		queue := make(clientInputQueue, 1)
		const ttl = 30 * time.Minute
		if !session.queueDetach(queue, nil, &clientDeparture{ttlNanos: int64(ttl)}) {
			t.Fatal("could not start the input barrier")
		}

		(<-queue).written <- 12
		session.inputBarrier(<-session.inputOffset)
		<-session.detachDeadline
		if step := session.advance(detachDeadlineExpired); step != writeDetachWithWarning {
			t.Fatalf("missing input acknowledgement: got action %v", step)
		}
		wire := session.departure.message()
		if wire.Type != "detach" || wire.TTLNanos != int64(ttl) || wire.Action != "" {
			t.Fatalf("lost retention on timeout: %+v", wire)
		}
		session.detachSent()
		if step := session.advance(inputAcknowledged); step != waitForDetachEvent {
			t.Fatal("a late acknowledgement sent detach twice")
		}

		<-session.detachDeadline
		if step := session.advance(detachDeadlineExpired); step != detachUnconfirmed {
			t.Fatalf("missing detach acknowledgement: got action %v", step)
		}
	})
}

func TestRejectedDetachKeepsTheWriterAndIgnoresItsLateBarrier(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var session clientTransition
		queue := make(clientInputQueue, 2)
		keys := func(s string) []term.KeyEvent { return []term.KeyEvent{{Data: []byte(s)}} }
		if !session.queueDetach(queue, keys("first"), &clientDeparture{}) {
			t.Fatal("first detach was not queued")
		}
		// The writer is still busy. Detach times out waiting for input and the
		// daemon refuses the pin, leaving the same terminal attached.
		if step := session.advance(detachDeadlineExpired); step != writeDetachWithWarning {
			t.Fatalf("stalled writer: got action %v", step)
		}
		session.detachSent()
		session.advance(pinRejected)
		if !session.idle() || !session.queueDetach(queue, keys("second"), &clientDeparture{}) {
			t.Fatal("could not retry detach")
		}

		var terminal bytes.Buffer
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go writeAttachmentInput(ctx, &terminal, queue, nil, func(e clientEvent) {
			t.Errorf("unexpected writer event: %+v", e)
		})
		// The old marker finishes first. Only the retry's offset can reach the loop.
		barrier := session.inputBarrier(<-session.inputOffset)
		if terminal.String() != "firstsecond" || barrier.Type != "input_barrier" || barrier.TerminalOffset != uint64(terminal.Len()) {
			t.Fatalf("delivered %q with barrier %+v", terminal.String(), barrier)
		}
		if step := session.advance(inputAcknowledged); step != writeDetach {
			t.Fatalf("acknowledged retry: got action %v", step)
		}
	})
}

func TestSwitchCommitsOnlyAfterTheMatchingHandoffAndDetach(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var session clientTransition
		queue := make(clientInputQueue, 1)
		source := options{session: "parent", hold: &clientTransport{treeKey: "held"}}
		next := &sessionSwitch{to: options{session: "child"}}
		session.pending.await("handoff", "offer", time.Second)
		session.pending.handoff = next
		if _, err := session.commitHandoff(queue, "stale"); err != nil || len(queue) != 0 || session.detached(source) != nil {
			t.Fatal("unmatched commit started a switch")
		}
		if _, err := session.commitHandoff(queue, "offer"); err != nil {
			t.Fatal(err)
		}
		(<-queue).written <- 0
		session.inputBarrier(<-session.inputOffset)
		if session.advance(inputAcknowledged) != writeDetach {
			t.Fatal("could not send detach for the committed switch")
		}
		if !session.departure.reserveTree() || session.departure.message().Action != "switch" {
			t.Fatal("switch did not reserve its source tree")
		}
		session.detachSent()
		if session.detached(source) != next || next.from.session != source.session || next.to.fromTree != source.hold.treeKey {
			t.Fatal("confirmed switch lost its source or reservation")
		}
	})
}

func TestApprovalNeedsItsOwnAckAndAConfirmedDetach(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var session clientTransition
		queue := make(clientInputQueue, 1)
		session.pending.await("approval", "token", requestTimeout)
		session.pending.approval = &requestRecord{ID: "request"}
		if err := session.acknowledgeApproval(queue, "stale"); err != nil || len(queue) != 0 {
			t.Fatal("another request's acknowledgement started approval")
		}
		// The acknowledgement and the timeout can both be ready in the same select.
		time.Sleep(requestTimeout)
		if err := session.acknowledgeApproval(queue, "token"); err != nil || len(queue) != 0 {
			t.Fatal("expired offer started approval")
		}
		session.pending.take()
		session.pending.await("approval", "new-token", requestTimeout)
		session.pending.approval = &requestRecord{ID: "request"}
		if err := session.acknowledgeApproval(queue, "new-token"); err != nil || len(queue) != 1 {
			t.Fatalf("valid acknowledgement failed to queue approval: %v", err)
		}
		if session.detached(options{}) != nil {
			t.Fatal("entered approval before sending detach")
		}
		(<-queue).written <- 0
		session.inputBarrier(<-session.inputOffset)
		if session.advance(inputAcknowledged) != writeDetach {
			t.Fatal("approval did not drain the source terminal")
		}
		session.detachSent()
		source := options{instance: "source"}
		approval, ok := session.detached(source).(*localApproval)
		if !ok || approval.source.instance != source.instance || approval.request.ID != "request" {
			t.Fatal("confirmed detach did not transfer the acknowledged approval")
		}
	})
}

func TestCancelledSwitchReusesThePendingDetachAndReservation(t *testing.T) {
	var session clientTransition
	queue := make(clientInputQueue, 1)
	next := &sessionSwitch{to: options{session: "child"}}
	if !session.switchTo(queue, next) {
		t.Fatal("could not queue a switch")
	}
	source := options{session: "parent", hold: &clientTransport{treeKey: "held"}}
	// The queue is still full. Cancelling must redirect this detach to its
	// source without adding a second marker or abandoning the held terminal.
	if target, ok := session.pendingSwitch(); !ok || target != next {
		t.Fatal("lost the destination that must receive the cancellation")
	}
	if !session.returnToSource(queue, source) {
		t.Fatal("could not redirect the pending detach")
	}
	(<-queue).written <- 0
	session.inputBarrier(<-session.inputOffset)
	if session.advance(inputAcknowledged) != writeDetach {
		t.Fatal("cancelled switch did not finish draining")
	}
	session.detachSent()
	back, ok := session.detached(source).(*sessionSwitch)
	if !ok || !back.to.recovering || back.to.session != source.session || back.to.hold != source.hold {
		t.Fatal("cancellation did not return to the reserved source")
	}
}

func TestDaemonRequestedDetachDoesNotPinOrReserveAgain(t *testing.T) {
	var session clientTransition
	session.pending.await("session_targets", "lookup", time.Minute)
	if session.advance(daemonRequestedDetach) != writeDetach {
		t.Fatal("daemon request waited for keyboard input")
	}
	if session.departure.reserveTree() || session.departure.message().Action != "switch" {
		t.Fatal("daemon already pinned the session")
	}
	session.detachSent()
	if session.pending.received("session_targets", "lookup") || session.advance(daemonRequestedDetach) != waitForDetachEvent {
		t.Fatal("late lookup or repeated detach reopened the transition")
	}
}
