package main

import (
	"context"
	"fmt"
	"net"
	"runtime"
	"time"

	"github.com/jay-waves/sshore/internal/mnt/sftp"
	"github.com/jay-waves/sshore/internal/tmux"
)

func (s *shellTask) serveRoutedResource(c net.Conn, request message) {
	fail := func(err error) {
		_ = writeMessage(c, message{Type: "error", SoftwareVersion: version, Error: err.Error()})
	}
	if err := checkPeerVersion(request.SoftwareVersion, "resource client"); err != nil {
		fail(err)
		return
	}
	if request.Instance == 0 {
		fail(fmt.Errorf("resource shell changed or unavailable"))
		return
	}
	if len(request.Operations) != 1 || validateOperations(request.Operations) != nil {
		fail(fmt.Errorf("invalid resource operation"))
		return
	}
	op := request.Operations[0]
	if len(request.ResourceRoute) != 0 {
		if err := s.relayResourceRoute(c, request); err != nil {
			fail(err)
		}
		return
	}
	if err := s.consumeResourceApproval(request); err != nil {
		fail(err)
		return
	}
	var reverseRoute net.Conn
	var releasePeer func()
	if request.Peer != nil {
		releasePeer = beginIncomingTask(*request.Peer, func() {
			_ = c.Close()
			if reverseRoute != nil {
				_ = reverseRoute.Close()
			}
		})
		defer releasePeer()
	}
	if op.Kind == "tunnel" {
		backend, ok := tunnelBackend.(reverseTunnelPlatform)
		if !ok {
			fail(errReverseTunUnsupported)
			return
		}
		var err error
		reverseRoute, err = backend.connectReverse(op.WorkerID, op.Protocol)
		if err != nil {
			fail(err)
			return
		}
		defer reverseRoute.Close()
	}
	if writeMessage(c, message{Type: "resource_ready", SoftwareVersion: version}) != nil {
		return
	}
	if op.Kind == "tunnel" {
		relayRoute(c, reverseRoute)
		return
	}
	approval := sftp.Approval{
		Session: request.Name, PID: request.PID, ID: request.ApprovalID, Instance: request.Instance.String(),
		Path: op.Path, ReadOnly: op.ReadOnly,
	}
	account, _ := localMachineIdentity()
	_ = sftp.Serve(c, account, "", &approval, beginIncomingMountTask)
}
func (s *shellTask) consumeResourceApproval(request message) error {
	return s.session.Inspect(func(state tmux.Snapshot) error {
		if state.State == tmux.StateExited || state.Stopping || state.Attaching || state.Active != nil ||
			state.PID <= 0 || state.PID != request.PID || s.id() != request.Instance || state.Name != request.Name {
			return fmt.Errorf("approved shell changed or remains attached; request the operation again")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.resourceApproval.authorize(request)
	})
}

func (s *shellTask) relayResourceRoute(c net.Conn, request message) error {
	if runtime.GOOS == "windows" {
		return fmt.Errorf("Windows hosted shells do not support nested routes")
	}
	hop := request.ResourceRoute[0]
	if len(request.ResourceRoute) >= maxConnectionHops || hop.Parent != s.id() {
		return fmt.Errorf("resource route parent changed")
	}
	request.ResourceRoute = request.ResourceRoute[1:]
	next := request.Instance
	if len(request.ResourceRoute) != 0 {
		next = request.ResourceRoute[0].Parent
	}
	var route *shellRoute
	if err := s.session.Inspect(func(state tmux.Snapshot) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		route = s.shellRoutes[hop.Token]
		if state.State == tmux.StateExited || state.Stopping || route == nil || route.target.id() != next || route.drain.Err() != nil {
			return fmt.Errorf("resource route is unavailable")
		}
		return nil
	}); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(route.drain, requestTimeout)
	defer cancel()
	stream, err := dialHostedTask(ctx, next, time.Second)
	if err != nil {
		return fmt.Errorf("open independent resource route: %w", err)
	}
	defer stream.Close()
	_ = stream.SetDeadline(time.Time{})
	stop := context.AfterFunc(ctx, func() { stream.Close() })
	reply, err := exchangeRouteRequest(stream, request)
	if err != nil {
		stop()
		return err
	}
	if !stop() {
		return ctx.Err()
	}
	if err := checkPeerVersion(reply.SoftwareVersion, "resource route"); err != nil {
		return err
	}
	if err := writeMessage(c, reply); err != nil || reply.Type != "resource_ready" {
		return nil
	}
	cancel()
	relayRoute(c, stream)
	return nil
}
