//go:build linux || windows

package main

import (
	"context"
	"fmt"
	"net"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/files/mountfs"
	"github.com/jay-waves/sshore/internal/tmux"
)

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
		if relay == nil {
			fail(fmt.Errorf("Windows hosted shells do not support nested routes"))
		} else if err := relay(c, request); err != nil {
			fail(err)
		}
		return
	}
	if op.Kind == listFiles {
		if err := s.serveFileListing(c, request); err != nil {
			fail(err)
		}
		return
	}
	if _, err := s.consumeResourceApproval(request); err != nil {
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

func (s *shellTask) serveFileListing(c net.Conn, request message) error {
	if request.Compression != files.SnappyFramed {
		return fmt.Errorf("invalid resource browser compression")
	}
	scope, err := s.consumeResourceApproval(request)
	if err != nil {
		return err
	}
	stop := context.AfterFunc(scope, func() { _ = c.Close() })
	defer stop()
	if err := writeMessage(c, message{Type: "resource_ready", SoftwareVersion: version, Compression: request.Compression}); err != nil {
		return err
	}
	_ = copyfs.ServeBrowser(files.SFTPStream(c, true))
	return nil
}

func (s *shellTask) consumeResourceApproval(request message) (context.Context, error) {
	var scope context.Context
	err := s.session.Inspect(func(state tmux.Snapshot) error {
		if state.State == tmux.StateExited || state.Stopping || state.Attaching || state.Active != nil ||
			state.PID <= 0 || state.PID != request.PID || state.ID != request.Instance || state.Name != request.Name {
			return fmt.Errorf("approved shell changed or remains attached; request the operation again")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := s.resourceApproval.authorize(request); err != nil {
			return err
		}
		scope = s.resourceApproval.scope
		return nil
	})
	return scope, err
}
