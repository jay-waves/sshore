package main

import (
	"context"
	"fmt"

	"github.com/jay-waves/sshore/internal/tmux"
)

type resourceApproval struct {
	id        string
	source    *tmux.Attachment
	treeKey   string
	operation operation
	scope     context.Context
	cancel    context.CancelFunc
	succeeded bool
	used      bool
}

// The owner holds s.mu. Closing scope wakes the requesting helper.
func (s *shellTask) finishApprovalLocked(succeeded bool) {
	grant := s.resourceApproval
	s.resourceApproval = nil
	grant.succeeded = succeeded
	grant.cancel()
}

func (s *shellTask) withdrawApproval(grant *resourceApproval) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.resourceApproval == grant {
		s.finishApprovalLocked(false)
	}
}

func (s *shellTask) reserveApproval(id, treeKey string) (*resourceApproval, error) {
	var grant *resourceApproval
	err := s.session.Inspect(func(state tmux.Snapshot) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		grant = s.resourceApproval
		if grant == nil || grant.id != id || grant.source != state.Active ||
			state.Stopping || grant.treeKey != "" {
			return fmt.Errorf("approval request expired")
		}
		grant.treeKey = treeKey
		return nil
	})
	return grant, err
}

func (s *shellTask) resumeApproval(p *tmux.Attachment, m message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	grant := s.resourceApproval
	if grant == nil || grant.source == p {
		return
	}
	ok := approvalResumeSucceeded(s.attachment == p && s.canApprove, grant, m)
	s.finishApprovalLocked(ok)
}

func approvalResumeSucceeded(canApprove bool, grant *resourceApproval, m message) bool {
	if !canApprove || grant == nil || m.ApprovalID != grant.id || grant.treeKey == "" ||
		m.TreeKey != grant.treeKey || m.Code != 0 {
		return false
	}
	// Reverse exports start a fresh SSH service instead of opening a routed resource.
	return grant.used || grant.operation.Kind == "mount-reverse"
}

func (grant *resourceApproval) authorize(request message) error {
	if grant == nil || grant.id != request.ApprovalID || grant.treeKey == "" || grant.used {
		return fmt.Errorf("resource approval changed or was already used; request the operation again")
	}
	if len(request.Operations) != 1 || request.Action != "" || grant.operation != request.Operations[0] {
		return fmt.Errorf("operation does not match the resource approval")
	}
	grant.used = true
	return nil
}
