package main

import (
	"fmt"
	"net"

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
		if tunnelBackend.connectReverse == nil {
			fail(errReverseTunUnsupported)
			return
		}
		var err error
		reverseRoute, err = tunnelBackend.connectReverse(op.WorkerID, op.Protocol)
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
