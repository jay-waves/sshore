//go:build linux || windows

package main

import (
	"fmt"
	"net"
	"slices"

	"github.com/jay-waves/sshore/internal/files/mountfs"
	"github.com/jay-waves/sshore/internal/tmux"
)

type resourceApproval struct {
	id            string
	operations    []operation
	mirroredBatch bool
}

func (s *shellTask) serveRoutedResource(c net.Conn, request message, relay func(net.Conn, message) error) {
	fail := func(err error) {
		_ = writeMessage(c, message{Type: "error", SoftwareVersion: version, Error: err.Error()})
	}
	if err := checkPeerVersion(request.SoftwareVersion, "resource client"); err != nil {
		fail(err)
		return
	}
	if !validTaskUID(request.Instance) {
		fail(fmt.Errorf("resource shell changed or unavailable"))
		return
	}
	if len(request.Operations) != 1 || validateOperations(request.Operations) != nil {
		fail(fmt.Errorf("invalid resource operation"))
		return
	}
	op := request.Operations[0]
	if op.Kind == "forward" && op.Forward.LocalPort == 0 {
		fail(fmt.Errorf("invalid forward request"))
		return
	}
	if len(request.ResourceRoute) != 0 {
		if op.Kind == "upload" || op.Kind == "download" {
			fail(fmt.Errorf("invalid file route"))
			return
		}
		if relay == nil {
			fail(fmt.Errorf("Windows hosted shells do not support nested routes"))
		} else if err := relay(c, request); err != nil {
			fail(err)
		}
		return
	}
	if err := s.consumeResourceApproval(request, op); err != nil {
		fail(err)
		return
	}
	switch op.Kind {
	case "forward":
		serveForward(c, op.Forward)
	case "upload", "download":
		if err := approvedRemoteTransfer(c, request); err != nil {
			fail(err)
		}
	case "mount":
		if writeMessage(c, message{Type: "resource_ready", SoftwareVersion: version}) != nil {
			return
		}
		approval := mountfs.Approval{
			Session: request.Name, PID: request.PID, ID: request.ApprovalID, Instance: request.Instance,
			Path: op.Path, ReadOnly: op.ReadOnly,
		}
		account, _ := localMachineIdentity()
		_ = mountfs.Serve(c, version, account, "", &approval, beginIncomingMountTask)
	}
}

func (s *shellTask) consumeResourceApproval(request message, op operation) error {
	return s.session.Inspect(func(state tmux.Snapshot) error {
		if state.State == tmux.StateExited || state.Stopping || state.Attaching || state.Active != nil ||
			state.PID <= 0 || state.PID != request.PID || state.ID != request.Instance || state.Name != request.Name {
			return fmt.Errorf("approved shell changed or remains attached; request the operation again")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		grant := &s.resourceApproval
		if grant.id == "" || grant.id != request.ApprovalID {
			return fmt.Errorf("resource approval changed or was already used; request the operation again")
		}
		consumed := 1
		if grant.mirroredBatch {
			// A local bind can fail before the host sees the mapping. Retire skipped
			// grants together with the next exact match to keep the batch single-use.
			consumed = slices.Index(grant.operations, op) + 1
		} else {
			expected := grant.operations[0]
			if expected.Kind == "forward" {
				expected.Forward.LocalPort = op.Forward.LocalPort
			}
			if expected != op {
				consumed = 0
			}
		}
		if consumed == 0 {
			return fmt.Errorf("operation does not match the resource approval")
		}
		grant.operations = grant.operations[consumed:]
		if len(grant.operations) == 0 {
			*grant = resourceApproval{}
		}
		return nil
	})
}
