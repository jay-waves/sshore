package main

import (
	"bytes"
	"context"
	"regexp"
	"testing"
	"testing/synctest"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	"github.com/jay-waves/sshore/internal/term"
)

func TestDetachWaitsSeparatelyForInputAndForTheDaemon(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var session clientTransition
		queue := newClientInputQueue(1)
		const ttl = 30 * time.Minute
		if !session.queueDetach(queue, nil, &clientDeparture{ttlNanos: int64(ttl)}) {
			t.Fatal("could not start the input barrier")
		}

		(<-queue.batches).written <- 12
		session.inputBarrier(<-session.departure.inputOffset)
		<-session.departure.replyDeadline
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

		<-session.departure.replyDeadline
		if step := session.advance(detachDeadlineExpired); step != detachUnconfirmed {
			t.Fatalf("missing detach acknowledgement: got action %v", step)
		}
	})
}

func TestApprovalLockDropsQueuedInputButDeliversDetachMarker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queue := newClientInputQueue(1)
		keys := func(text string) []term.KeyEvent { return []term.KeyEvent{{Data: []byte(text)}} }
		queue.offer(keys("already queued"), nil)
		queue.lock()
		var transition clientTransition
		if !transition.queueDetach(queue, nil, &clientDeparture{approval: &requestRecord{}}) {
			t.Fatal("a full input queue blocked approval")
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var terminal bytes.Buffer
		go writeAttachmentInput(ctx, &terminal, queue, nil, func(e clientEvent) {
			t.Errorf("unexpected writer event: %+v", e)
		})
		if offset := <-transition.departure.inputOffset; offset != 0 || terminal.Len() != 0 {
			t.Fatalf("stale input reached the terminal: %q at offset %d", terminal.String(), offset)
		}
		queue.unlock()
		written := make(chan uint64, 1)
		queue.offer(keys("new input"), written)
		<-written
		if terminal.String() != "new input" {
			t.Fatalf("terminal received %q", terminal.String())
		}
	})
}

func TestRejectedDetachKeepsTheWriterAndIgnoresItsLateBarrier(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var session clientTransition
		queue := newClientInputQueue(2)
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
		barrier := session.inputBarrier(<-session.departure.inputOffset)
		if terminal.String() != "firstsecond" || barrier.Type != "input_barrier" || barrier.TerminalOffset != uint64(terminal.Len()) {
			t.Fatalf("delivered %q with barrier %+v", terminal.String(), barrier)
		}
		if step := session.advance(inputAcknowledged); step != writeDetach {
			t.Fatalf("acknowledged retry: got action %v", step)
		}
	})
}

func TestSwitchWaitsForConfirmedDetach(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var session clientTransition
		queue := newClientInputQueue(1)
		source := options{session: "parent", hold: &clientTransport{treeKey: "held"}}
		next := &sessionSwitch{to: options{session: "child"}}
		if !session.switchTo(queue, next) {
			t.Fatal("could not queue the offered target")
		}
		if target, approval := session.detached(source); target != nil || approval != nil {
			t.Fatal("entered target before sending detach")
		}
		(<-queue.batches).written <- 0
		session.inputBarrier(<-session.departure.inputOffset)
		if session.advance(inputAcknowledged) != writeDetach {
			t.Fatal("could not send detach for the committed switch")
		}
		if !session.departure.reserveTree() || session.departure.message().Action != "switch" {
			t.Fatal("switch did not reserve its source tree")
		}
		session.detachSent()
		if target, approval := session.detached(source); target != next || approval != nil || next.from.session != source.session || next.to.fromTree != source.hold.treeKey {
			t.Fatal("confirmed switch lost its source or reservation")
		}
	})
}

func TestApprovalWaitsForAConfirmedDetach(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var session clientTransition
		queue := newClientInputQueue(1)
		if !session.queueDetach(queue, nil, &clientDeparture{approval: &requestRecord{ID: "request"}}) {
			t.Fatal("could not queue the approval")
		}
		if target, approval := session.detached(options{}); target != nil || approval != nil {
			t.Fatal("entered approval before sending detach")
		}
		(<-queue.batches).written <- 0
		session.inputBarrier(<-session.departure.inputOffset)
		if session.advance(inputAcknowledged) != writeDetach {
			t.Fatal("approval did not drain the source terminal")
		}
		session.detachSent()
		source := options{instance: 0x12345678}
		target, approval := session.detached(source)
		if target != nil || approval == nil || approval.source.instance != source.instance || approval.request.ID != "request" {
			t.Fatal("confirmed detach did not transfer the approval")
		}
	})
}

func TestCancelledSwitchReusesThePendingDetachAndReservation(t *testing.T) {
	var session clientTransition
	queue := newClientInputQueue(1)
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
	(<-queue.batches).written <- 0
	session.inputBarrier(<-session.departure.inputOffset)
	if session.advance(inputAcknowledged) != writeDetach {
		t.Fatal("cancelled switch did not finish draining")
	}
	session.detachSent()
	back, approval := session.detached(source)
	if approval != nil || back == nil || !back.to.recovering || back.to.session != source.session || back.to.hold != source.hold {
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

func TestSessionNoticePreservesRawTerminalNewlines(t *testing.T) {
	var output bytes.Buffer
	logutil.New(sessionNoticeOutput{&output}).Info("Exited (code 130)\nNow in: calling terminal")
	pattern := regexp.MustCompile(`^\r\n\[[^]]+\] \[INFO\] "Exited \(code 130\)\\nNow in: calling terminal"\r\n$`)
	if !pattern.MatchString(output.String()) {
		t.Fatalf("unexpected session notice %q", output.String())
	}
}
