package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"

	logutil "github.com/jay-waves/sshore/internal/log"
)

func requestShellRetention(c io.ReadWriter, request message) error {
	request.SoftwareVersion = version
	if err := writeMessage(c, request); err != nil {
		return err
	}
	reply, err := readMessage(c)
	if err != nil {
		return err
	}
	if reply.Type != "pinned" {
		return fmt.Errorf("%s: %s", request.Type, reply.Error)
	}
	return nil
}

// A root lease belongs to the frontend. A child on another daemon gets its
// parent identity and private entry token from this lease.
func (s *shellTask) serveOwner(c net.Conn, m message) (result error) {
	if m.Instance != s.Instance || m.SoftwareVersion != version ||
		m.Owner != 0 || m.Token != "" ||
		!s.session.ClaimOwner() {
		return writeMessage(c, message{Type: "error", Error: "shell owner unavailable"})
	}
	defer func() { s.ownerConnectionEnded(result) }()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-s.session.Done():
			c.Close()
		case <-done:
		}
	}()
	if activity := accountActivity.Load(); activity != nil {
		return activity.serve(c, leaseRequest{Kind: "heartbeat"}, s.Hosted)
	}
	return fmt.Errorf("account daemon unavailable")
}

func (s *shellTask) ownerConnectionEnded(cause error) {
	live, stopping := s.session.OwnerEnded()
	if !live {
		return
	}
	reason := "Shell owner released its lease"
	level := slog.LevelInfo
	if cause == io.EOF {
		reason = "Shell owner connection closed"
	} else if cause != nil {
		level = slog.LevelError
		reason = "Shell owner connection ended: " + cleanText(cause.Error())
	}
	s.reportScopeEnd(level, reason, stopping)
}

func (s *shellTask) reportParentEnd(parent string, stopping bool) {
	s.reportScopeEnd(slog.LevelInfo, "Parent shell "+taskNumber(parent).String()+" ended", stopping)
}

func (s *shellTask) reportScopeEnd(level slog.Level, reason string, stopping bool) {
	outcome := "Keeping pinned shell."
	if stopping {
		outcome = "Stopping unpinned shell."
	}
	logutil.WithID(s.registry.log, s.Instance.String()).Log(context.Background(), level, fmt.Sprintf("%s. %s", reason, outcome))
}

func (s *shellTask) reportReapFailure(err error) {
	logutil.WithID(s.registry.log, s.Instance.String()).Error(fmt.Sprintf("Could not stop unpinned shell: %s", cleanText(err.Error())))
}

func (s *shellTask) retainedChildren() []retainedShell {
	var retained []retainedShell
	for _, child := range s.session.RetainedChildren() {
		retained = append(retained, retainedShell{Instance: taskNumber(child.ID), Name: child.Name, PinUntil: child.PinUntil})
	}

	slices.SortFunc(retained, func(a, b retainedShell) int {
		return cmp.Or(cmp.Compare(a.Host, b.Host), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Instance, b.Instance))
	})
	return retained[:min(len(retained), 64)]
}
