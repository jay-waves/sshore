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
		queue := make(clientInputQueue, 1)
		const ttl = 30 * time.Minute
		if !session.queueDetach(queue, nil, clientDeparture{ttl: ttl}) {
			t.Fatal("could not start the input barrier")
		}

		(<-queue).written <- 12
		session.inputBarrier(<-session.departure.inputOffset)
		<-session.departure.replyDeadline
		if session.departure.sent {
			t.Fatal("input timeout skipped detach")
		}
		wire := session.departure.message()
		if wire.Type != "detach" || wire.TTLNanos != ttl.Nanoseconds() || wire.Switch {
			t.Fatalf("lost retention on timeout: %+v", wire)
		}
		session.departure.detachSent()
		if session.departure.inputDrained() {
			t.Fatal("a late acknowledgement sent detach twice")
		}

		<-session.departure.replyDeadline
		if !session.departure.sent {
			t.Fatal("reply timeout lost pending detach")
		}
	})
}

func TestDetachMarkerFollowsQueuedInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queue := make(clientInputQueue, 2)
		keys := func(text string) []term.KeyEvent { return []term.KeyEvent{{Data: []byte(text)}} }
		queue.offer(keys("already queued"), nil)
		var transition clientTransition
		if !transition.queueDetach(queue, nil, clientDeparture{}) {
			t.Fatal("detach marker was not queued")
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var terminal bytes.Buffer
		go writeAttachmentInput(ctx, &terminal, queue, nil, func(e clientEvent) {
			t.Errorf("unexpected writer event: %+v", e)
		})
		if offset := <-transition.departure.inputOffset; offset != uint64(len("already queued")) || terminal.String() != "already queued" {
			t.Fatalf("terminal received %q at offset %d", terminal.String(), offset)
		}
		written := make(chan uint64, 1)
		queue.offer(keys("new input"), written)
		<-written
		if terminal.String() != "already queuednew input" {
			t.Fatalf("terminal received %q", terminal.String())
		}
	})
}

func TestRejectedDetachKeepsTheWriterAndIgnoresItsLateBarrier(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var session clientTransition
		queue := make(clientInputQueue, 2)
		keys := func(s string) []term.KeyEvent { return []term.KeyEvent{{Data: []byte(s)}} }
		if !session.queueDetach(queue, keys("first"), clientDeparture{}) {
			t.Fatal("first detach was not queued")
		}
		// The writer is still busy. Detach times out waiting for input and the
		// daemon refuses the pin, leaving the same terminal attached.
		<-session.departure.replyDeadline
		session.departure.detachSent()
		session.departure = clientDeparture{}
		if !session.idle() || !session.queueDetach(queue, keys("second"), clientDeparture{}) {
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
		if !session.departure.inputDrained() {
			t.Fatal("retry ignored input acknowledgement")
		}
	})
}

func TestSwitchWaitsForConfirmedDetach(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var session clientTransition
		queue := make(clientInputQueue, 1)
		source := clientTarget{options: options{instance: 1}, hold: &clientTransport{treeKey: "held"}}
		next := &clientTarget{options: options{instance: 2}}
		if !session.switchTo(queue, next) {
			t.Fatal("could not queue the offered target")
		}
		if target := session.departure.detached(source); target != nil {
			t.Fatal("entered target before sending detach")
		}
		(<-queue).written <- 0
		session.inputBarrier(<-session.departure.inputOffset)
		if !session.departure.inputDrained() {
			t.Fatal("could not send detach for the committed switch")
		}
		if !session.departure.reserveTree() || !session.departure.message().Switch {
			t.Fatal("switch did not reserve its source tree")
		}
		session.departure.detachSent()
		if target := session.departure.detached(source); target != next || next.fromTree != source.hold.treeKey {
			t.Fatal("confirmed switch lost its source or reservation")
		}
	})
}

func TestCancelledSwitchReusesThePendingDetachAndReservation(t *testing.T) {
	var session clientTransition
	queue := make(clientInputQueue, 1)
	next := &clientTarget{options: options{instance: 2}}
	if !session.switchTo(queue, next) {
		t.Fatal("could not queue a switch")
	}
	source := clientTarget{options: options{instance: 1}, hold: &clientTransport{treeKey: "held"}}
	// The queue is still full. Cancelling must redirect this detach to its
	// source without adding a second marker or abandoning the held terminal.
	if target, ok := session.pendingSwitch(); !ok || target != next {
		t.Fatal("lost the destination that must receive the cancellation")
	}
	if !session.returnToSource(queue, source) {
		t.Fatal("could not redirect the pending detach")
	}
	(<-queue).written <- 0
	session.inputBarrier(<-session.departure.inputOffset)
	if !session.departure.inputDrained() {
		t.Fatal("cancelled switch did not finish draining")
	}
	session.departure.detachSent()
	back := session.departure.detached(source)
	if back == nil || !back.recovering || back.instance != source.instance || back.hold != source.hold {
		t.Fatal("cancellation did not return to the reserved source")
	}
}

func TestDaemonRequestedDetachDoesNotPinOrReserveAgain(t *testing.T) {
	var session clientTransition
	session.pending = clientReply{kind: consoleTargetLookup, done: make(chan lookupResult)}
	if !session.daemonDetach() {
		t.Fatal("daemon request waited for keyboard input")
	}
	if session.departure.reserveTree() || !session.departure.message().Switch {
		t.Fatal("daemon already pinned the session")
	}
	session.departure.detachSent()
	if session.pending.done != nil || session.daemonDetach() {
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

func TestDetachNotice(t *testing.T) {
	const id TaskID = 0x12345671
	until := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name         string
		route        options
		shell        Shell
		localConsole bool
		until        time.Time
		title, hint  string
	}{
		{"local", options{local: true, instance: id}, Shell{Instance: id}, true, time.Time{},
			"Detached from :12345671 (kept until next attach)", "Resume here with attach 12345671"},
		{"remote screen", options{host: "work", instance: id}, Shell{Instance: id, Pinned: true}, false, time.Time{},
			"Detached from work:12345671 (persistent screen)", "Resume with ssho attach 12345671"},
		{"child deadline", options{host: "work", instance: id}, Shell{Instance: id, Owner: 1}, false, until,
			"Detached from work:12345671 (kept until next attach or " + until.Local().Format(time.RFC3339) + ")",
			"In the parent shell, press Ctrl+B s and enter attach 12345671"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			title, hint := detachNotice(clientTarget{options: tc.route}, tc.shell, tc.localConsole, tc.until)
			if title != tc.title || hint != tc.hint {
				t.Fatalf("got %q / %q, want %q / %q", title, hint, tc.title, tc.hint)
			}
		})
	}
}

func TestShellRetentionInList(t *testing.T) {
	var out bytes.Buffer
	writeListWidth(&out, inventory{Shells: []Shell{
		{Instance: 0x12345671, State: taskDetached, Pinned: true},
		{Instance: 0x12345681, State: taskDetached, Pinned: true, Screen: true},
	}}, 0, false, 120)
	for _, pattern := range []string{`12345671.*kept until next attach`, `12345681.*persistent screen`} {
		if !regexp.MustCompile(pattern).Match(out.Bytes()) {
			t.Fatalf("missing %q in task list:\n%s", pattern, out.String())
		}
	}
}
