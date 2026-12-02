package main

import (
	"context"
	"fmt"
	"slices"

	"github.com/jay-waves/sshore/internal/tmux"
)

type resourceApproval struct {
	id          string
	source      *attachment
	treeKey     string
	operations  []operation
	exactPorts  bool
	scope       context.Context
	cancel      context.CancelFunc
	succeeded   bool
	selectedDir string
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
		if grant == nil || grant.id != id || grant.source.Attachment != state.Active ||
			state.Stopping || grant.treeKey != "" {
			return fmt.Errorf("approval request expired")
		}
		grant.treeKey = treeKey
		return nil
	})
	return grant, err
}

func (s *shellTask) resumeApproval(p *attachment, m message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	grant := s.resourceApproval
	if grant == nil || grant.source == p {
		return
	}
	// The original client reports the result as it takes back the reserved terminal.
	ok := p.canApprove && m.ApprovalID == grant.id && grant.treeKey != "" &&
		m.TreeKey == grant.treeKey && m.Code == 0
	if len(grant.operations) == 1 && grant.operations[0].Kind == listFiles {
		ok = ok && (m.Directory == "" || validBrowserResult(m.Directory))
		if ok {
			grant.selectedDir = m.Directory
		}
	} else {
		ok = ok && len(grant.operations) == 0
	}
	s.finishApprovalLocked(ok)
}

func (grant *resourceApproval) authorize(request message) error {
	op := request.Operations[0]
	if grant == nil || grant.id != request.ApprovalID || grant.treeKey == "" || len(grant.operations) == 0 {
		return fmt.Errorf("resource approval changed or was already used; request the operation again")
	}
	expected := grant.operations[0]
	if request.Action != "" || op.Recursive && request.FileName != "" {
		return fmt.Errorf("operation does not match the resource approval")
	}
	consumed := 1
	if grant.exactPorts {
		// A local bind can fail before the host sees the mapping. Retire skipped
		// grants together with the next exact match to keep the batch single-use.
		consumed = slices.Index(grant.operations, op) + 1
	} else {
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
	return nil
}
