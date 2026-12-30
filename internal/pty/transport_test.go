package pty

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

func testClient(t *testing.T, handle func(*WorkerSession)) *Client {
	t.Helper()
	a, b := net.Pipe()
	deadline := time.Now().Add(5 * time.Second)
	a.SetDeadline(deadline)
	b.SetDeadline(deadline)
	done := make(chan error, 1)
	go func() { done <- Serve(b, handle) }()
	mux, err := yamux.Client(a, config())
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{mux: mux}
	t.Cleanup(func() {
		c.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("worker did not stop")
		}
	})
	return c
}

func openTestSession(t *testing.T, c *Client, id string) *Session {
	t.Helper()
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	info, err := s.Start(Start{ID: id})
	if err != nil || info.PID != 42 || info.Shell != "sh" || info.Directory != "/tmp" {
		t.Fatalf("readiness %v: %v", info, err)
	}
	return s
}

func TestBackpressureAndHalfClose(t *testing.T) {
	full := make(chan struct{})
	released := make(chan struct{})
	c := testClient(t, func(s *WorkerSession) {
		start, err := s.ReceiveStart()
		if err != nil {
			t.Error(err)
			return
		}
		s.Notify(Event{Info: Info{PID: 42, Shell: "sh", Directory: "/tmp"}})
		if start.ID == "slow" {
			// Fill one receive window and leave its reader idle.
			if _, err := s.Data().Write(make([]byte, config().MaxStreamWindowSize)); err != nil {
				t.Error(err)
				return
			}
			close(full)
			go func() { s.Data().Write([]byte("blocked")); close(released) }()
			r, err := s.Receive()
			if err != nil || !r.Inspect {
				t.Errorf("control %v: %v", r, err)
				return
			}
			s.Notify(Event{Info: Info{PID: 43}})
			if _, err := s.Receive(); !errors.Is(err, io.EOF) {
				t.Errorf("cancel: %v", err)
			}
			return
		}
		// Produce output only after receiving EOF on the input side.
		input, err := io.ReadAll(s.Data())
		if err != nil {
			t.Error(err)
			return
		}
		s.Data().Write(input)
		s.Notify(Event{Exited: true, Code: 37})
	})
	slow := openTestSession(t, c, "slow")
	select {
	case <-full:
	case <-time.After(3 * time.Second):
		t.Fatal("window did not fill")
	}
	if err := slow.enc.Encode(Request{Inspect: true}); err != nil {
		t.Fatal(err)
	}
	var report Event
	if err := slow.dec.Decode(&report); err != nil || report.Info.PID != 43 {
		t.Fatalf("inspect %v: %v", report, err)
	}
	fast := openTestSession(t, c, "fast")
	payload := []byte("tail\x00\xff")
	if _, err := fast.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := fast.CloseInput(); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	code, err := fast.Wait(&output)
	if err != nil || code != 37 || !bytes.Equal(payload, output.Bytes()) {
		t.Fatalf("exit %d output %q: %v", code, output.Bytes(), err)
	}
	select {
	case <-released:
		t.Fatal("write bypassed flow control")
	default:
	}
	if err := slow.Cancel(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-released:
	case <-time.After(3 * time.Second):
		t.Fatal("writer blocked after cancellation")
	}
}

func TestClosedWorkerPipe(t *testing.T) {
	client, worker := net.Pipe()
	defer client.Close()
	worker.Close()
	if err := Serve(worker, func(*WorkerSession) { t.Error("unexpected session") }); err != nil {
		t.Fatal(err)
	}
}

func TestStartupFailure(t *testing.T) {
	c := testClient(t, func(s *WorkerSession) {
		s.ReceiveStart()
		s.Notify(Event{Error: "invalid shell"})
	})
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.Start(Start{}); err == nil || err.Error() != "invalid shell" {
		t.Fatal(err)
	}
}

func TestLateInspection(t *testing.T) {
	release := make(chan struct{})
	c := testClient(t, func(w *WorkerSession) {
		w.ReceiveStart()
		w.Notify(Event{Info: Info{PID: 42, Shell: "sh", Directory: "/tmp"}})
		for _, dir := range []string{"old", "new"} {
			r, err := w.Receive()
			if err != nil || !r.Inspect {
				t.Errorf("inspect: %v %v", r, err)
				return
			}
			if dir == "old" {
				select {
				case <-release:
				case <-t.Context().Done():
					return
				}
			}
			w.Notify(Event{Info: Info{PID: 42, Directory: dir}})
		}
		w.Notify(Event{Exited: true})
	})
	s := openTestSession(t, c, "inspect")
	done := make(chan error, 1)
	go func() { _, err := s.Wait(io.Discard); done <- err }()
	if info := s.Inspect(); info.PID != 0 {
		t.Fatalf("unexpected report: %v", info)
	}
	s.mu.Lock()
	old := s.pending
	s.mu.Unlock()
	close(release)
	select {
	case <-old.done:
	case <-time.After(3 * time.Second):
		t.Fatal("late report not drained")
	}
	if info := s.Inspect(); info.Directory != "new" {
		t.Fatalf("stale report: %v", info)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
