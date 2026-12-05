package main

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"time"

	"github.com/jay-waves/sshore/internal/tmux"
	"github.com/pkg/sftp/v2/localfs"
)

func requestApprovalResult(ctx context.Context, ops []operation) (_ message, result error) {
	for i := range ops {
		if ops[i].Path != "" {
			if !filepath.IsAbs(ops[i].Path) {
				return message{}, fmt.Errorf("expected absolute operation path")
			}
			wire, err := localfs.EncodePath(ops[i].Path)
			if err != nil {
				return message{}, err
			}
			ops[i].Path = wire
		}
	}
	if err := validateOperations(ops); err != nil {
		return message{}, err
	}
	current := currentShell()
	if !current.Hosted {
		return message{}, fmt.Errorf("run this command inside an ssho shell")
	}
	c, err := dialHostedTask(ctx, current.instance(), requestTimeout)
	if err != nil {
		return message{}, err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	defer func() {
		if result != nil && ctx.Err() != nil {
			result = ctx.Err()
		}
	}()
	// Dial bounds setup and the request write. Human review and transfer may take longer.
	_ = c.SetReadDeadline(time.Time{})
	if err = writeMessage(c, message{Type: "approval_request", SoftwareVersion: version, Operations: ops}); err != nil {
		return message{}, err
	}
	m, err := readMessage(c)
	if err != nil {
		return message{}, err
	}
	if err = checkPeerVersion(m.SoftwareVersion, "approval host"); err != nil {
		return message{}, err
	}
	if m.Type != "approval_result" || m.Code != 0 && m.Code != 1 {
		return message{}, approvalResponseError(m)
	}
	return m, nil
}

func (s *shellTask) requestApproval(c net.Conn, m message) error {
	if err := checkPeerVersion(m.SoftwareVersion, "requesting helper"); err != nil {
		return err
	}
	if err := validateOperations(m.Operations); err != nil {
		return err
	}
	scope, cancel := context.WithCancel(context.Background())
	defer cancel()
	grant := &resourceApproval{
		id: newOpaqueUID(), operations: slices.Clone(m.Operations), scope: scope, cancel: cancel,
		exactPorts: m.Operations[0].Kind == "forward" && len(m.Operations) > 1,
	}
	for i := range grant.operations {
		grant.operations[i].LocalHint = ""
	}
	err := s.session.Inspect(func(state tmux.Snapshot) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		grant.source = s.frontends[state.Active]
		if state.Stopping || grant.source == nil || !grant.source.canApprove {
			return fmt.Errorf("no attached client available for approval")
		}
		if s.resourceApproval != nil {
			return fmt.Errorf("another approval is in progress")
		}
		s.resourceApproval = grant
		return nil
	})
	if err != nil {
		return err
	}
	defer s.withdrawApproval(grant)
	m.ApprovalID = grant.id
	if err := grant.source.controlMessage(m); err != nil {
		return err
	}
	// EOF on the original invocation withdraws its request, even while the origin is reviewing it.
	helperClosed := make(chan struct{})
	go func() {
		var b [1]byte
		_, _ = c.Read(b[:])
		close(helperClosed)
	}()
	select {
	case <-helperClosed:
		return nil
	case <-s.session.Done():
		return fmt.Errorf("requesting shell exited")
	case <-scope.Done():
		reply := message{Type: "approval_result", SoftwareVersion: version}
		if !grant.succeeded {
			reply.Code = 1
		}
		return writeMessage(c, reply)
	}
}
