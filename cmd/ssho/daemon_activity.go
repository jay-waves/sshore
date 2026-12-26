package main

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

type leaseRequest struct {
	Peer *PeerTask `json:"peer,omitempty"`
}

// All live advertisements and leases belong to the account daemon. No state
// file or PID scan can recreate a lease after its connection has gone away.
type daemonActivity struct {
	history historyStore
	record  Daemon
	host    HostInfo
	tasks   *daemonTasks
}

var accountActivity atomic.Pointer[daemonActivity]

func validateLeaseRequest(request leaseRequest) error {
	if request.Peer != nil && validateRemoteTask(*request.Peer) != nil {
		return fmt.Errorf("invalid origin resource record")
	}
	return nil
}

func openActivity(parent context.Context, r leaseRequest) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	record, err := ensureLocalDaemonContext(ctx)
	if err != nil {
		return nil, err
	}
	return dialDaemonStream(ctx, record.DaemonEndpoint, time.Now().Add(10*time.Second), dataLease, r)
}

func (s *daemonActivity) serve(c net.Conn, r leaseRequest, hosted bool) error {
	defer c.Close()
	if err := validateLeaseRequest(r); err != nil {
		return err
	}
	if r.Peer != nil {
		task, lease, err := s.tasks.registerPeer(*r.Peer, c)
		if err != nil {
			return err
		}
		defer s.tasks.finishPeerLease(task, lease)
	}
	heartbeat := hosted || r.Peer != nil
	if err := writeControlJSON(c, activityReady{Header: Header{Type: "activity_ready"}, Heartbeat: heartbeat}); err != nil {
		return err
	}
	_ = c.SetDeadline(time.Time{})
	// A local owner and its daemon sleep together. Elapsed time cannot
	// distinguish suspension from a dead client. The OS closes the socket
	// when the owner exits, even if the client cannot send a final message.
	if !heartbeat {
		_, err := readMessage(c)
		if err != nil {
			return err
		}
		return fmt.Errorf("unexpected activity message")
	}
	for {
		timeout := time.AfterFunc(heartbeatTimeout, func() { _ = c.Close() })
		m, err := readMessage(c)
		if !timeout.Stop() {
			return fmt.Errorf("heartbeat timed out")
		}
		if err != nil {
			return err
		}
		if m.Type != "pulse" {
			return fmt.Errorf("unexpected activity message")
		}
	}
}

func sendLeaseMessage(c net.Conn, kind string) error {
	_ = c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	defer c.SetWriteDeadline(time.Time{})
	return writeControlJSON(c, Header{Type: kind})
}

func leaseActivity(r leaseRequest) (func(), error) {
	c, err := openActivity(context.Background(), r)
	if err != nil {
		return nil, err
	}
	stop, _, err := acceptActivityLeaseControl(context.Background(), c, nil)
	return stop, err
}

func acceptActivityLeaseControl(ctx context.Context, c net.Conn, onStop func()) (func(), <-chan struct{}, error) {
	closeConnection := sync.OnceFunc(func() { _ = c.Close() })
	stop := context.AfterFunc(ctx, closeConnection)
	ready, err := receive[activityReady](c)
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
	case err != nil:
		err = fmt.Errorf("activity registration failed: %w", err)
	case ready.Type != "activity_ready":
		err = fmt.Errorf("unexpected activity registration reply: %s", ready.Type)
	}
	if err != nil {
		stop()
		closeConnection()
		return nil, nil, err
	}
	_ = c.SetDeadline(time.Time{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer closeConnection()
		defer stop()
		if ready.Heartbeat {
			go pulseLease(c, finished, closeConnection)
		}
		_, _ = readMessage(c)
		if onStop != nil {
			onStop()
		}
	}()
	return sync.OnceFunc(func() { closeConnection(); <-finished }), finished, nil
}

func pulseLease(c net.Conn, finished <-chan struct{}, closeConnection func()) {
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-finished:
			return
		case <-ticker.C:
			if sendLeaseMessage(c, "pulse") != nil {
				closeConnection()
				return
			}
		}
	}
}
