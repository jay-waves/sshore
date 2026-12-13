package tmux

import (
	"errors"
	"time"
)

type RetainedChild struct {
	Key, Name string
	ID        TaskID
	PinUntil  time.Time
}

// Events connects terminal transitions to the application. These callbacks are
// called with the task guard released. Exit runs before streams are closed.
type Events struct {
	Exit   func(*Attachment, Exit)
	Closed func()
}

type Exit struct {
	Code   int
	Err    error
	Reason string
}

// expireUnstarted closes a session that has no terminal when the timer fires.
func (t *Session) expireUnstarted(after time.Duration) {
	t.guard.Lock()
	defer t.guard.Unlock()
	if !t.startedLocked() && !t.exited() {
		t.setTimer(after, t.CloseUnstarted)
	}
}

// CloseUnstarted withdraws an unused registration after a failed switch or startup timeout.
func (t *Session) CloseUnstarted() {
	t.guard.Lock()
	if t.startedLocked() {
		t.guard.Unlock()
		return
	}
	owner, ok := t.beginCloseLocked()
	t.guard.Unlock()
	if ok {
		t.completeClose(owner)
	}
}

// Close withdraws the task from the tree and closes its streams and terminal.
func (t *Session) Close() {
	t.guard.Lock()
	owner, ok := t.beginCloseLocked()
	t.guard.Unlock()
	if ok {
		t.completeClose(owner)
	}
}

// Only the caller that withdraws the task may publish its completion.
func (t *Session) beginCloseLocked() (owner *Attachment, ok bool) {
	return t.endLocked(nodeClosing)
}

func (t *Session) completeClose(owner *Attachment) {
	t.cancelPending()
	if owner != nil {
		owner.Close()
	}
	if t.terminal != nil {
		_ = t.terminal.Close()
	}
	t.manager.forest.setParent(t.node, nil)
	if t.events.Closed != nil {
		t.events.Closed()
	}
	close(t.node.done)
}

// Stop requests process termination and waits for the terminal to close.
func (t *Session) Stop(reason string) error {
	t.guard.Lock()
	if t.exited() || t.stoppingLocked() {
		t.guard.Unlock()
		return t.waitForClose(5*time.Second, "shell has not finished stopping")
	}
	if reason == "" {
		reason = "shell stop requested"
	}
	t.stopReason = reason
	t.guard.Unlock()
	return t.stopTerminal()
}

func (t *Session) cancelPending() {
	t.guard.Lock()
	pending := t.pending
	t.guard.Unlock()
	if pending != nil {
		pending.Close()
	}
}

func (t *Session) stopTerminal() error {
	t.cancelPending()
	t.guard.Lock()
	terminal := t.terminal
	t.guard.Unlock()
	if terminal == nil {
		t.Close()
		return nil
	}
	if err := terminal.Stop(); err != nil {
		t.guard.Lock()
		if !t.exited() {
			t.stopReason = ""
		}
		t.guard.Unlock()
		return err
	}
	return t.waitForClose(10*time.Second, "shell process ended, but terminal cleanup timed out")
}

func (t *Session) waitForClose(timeout time.Duration, detail string) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-t.node.done:
		return nil
	case <-timer.C:
		return errors.New(detail)
	}
}

func (t *Session) terminalExited(err error) {
	t.guard.Lock()
	owner, ok := t.beginCloseLocked()
	exit := Exit{Err: err, Reason: t.stopReason}
	t.guard.Unlock()
	if !ok {
		return
	}
	defer t.completeClose(owner)
	if err != nil {
		exit.Code = 1
		if e, ok := errors.AsType[interface {
			error
			ExitCode() int
		}](err); ok {
			exit.Code = e.ExitCode()
		}
	}
	if t.events.Exit != nil {
		t.events.Exit(owner, exit)
	}
}

// RetainedChildren lists live, pinned direct children. The Exit callback can
// read this list before the children become independent roots.
func (t *Session) RetainedChildren() []RetainedChild {
	var retained []RetainedChild
	now := time.Now()
	for _, child := range t.manager.forest.children(t.node) {
		child.guard.Lock()
		if child.node.Parent() == t.node && !child.exited() && !child.stoppingLocked() && child.pinnedAt(now) {
			retained = append(retained, RetainedChild{Key: child.node.id, ID: child.id, Name: child.name, PinUntil: *child.pinUntil})
		}
		child.guard.Unlock()
	}
	return retained
}

func (t *Session) pinnedAt(now time.Time) bool {
	return t.pinUntil != nil && (t.pinUntil.IsZero() || now.Before(*t.pinUntil))
}

func (t *Session) pinStateLocked() (bool, time.Time) {
	if t.pinUntil == nil {
		return false, time.Time{}
	}
	return true, *t.pinUntil
}

// PinActive records retention without releasing the terminal.
func (t *Session) PinActive(expected *Attachment, ttl time.Duration) (*Attachment, time.Time, error) {
	t.guard.Lock()
	active := t.active
	if active == nil || expected != nil && active != expected {
		t.guard.Unlock()
		return nil, time.Time{}, errors.New("shell has no active attachment")
	}
	err := t.pinLocked(ttl)
	_, until := t.pinStateLocked()
	t.guard.Unlock()
	return active, until, err
}

func (t *Session) pinLocked(ttl time.Duration) error {
	if ttl < 0 {
		return errors.New("invalid pin duration")
	}
	if t.exited() || t.stoppingLocked() || !t.startedLocked() {
		return errors.New("shell is ending or has not started")
	}
	var deadline time.Time
	if ttl != 0 {
		deadline = time.Now().Add(ttl)
	}
	t.pinUntil = &deadline
	t.setTimer(ttl, func() {
		t.guard.Lock()
		t.reapUnretainedLocked()
		t.guard.Unlock()
	})
	return nil
}

// unretained reports when the owner has gone and no pin keeps the task alive.
// An active attachment can finish even if its last pin has expired.
func (t *Session) unretained(now time.Time) bool {
	if parent := t.node.Parent(); parent != nil && parent.Ended() {
		t.scopeLost = true
	}
	if t.pinUntil != nil {
		if t.pinnedAt(now) || t.scopeLost && t.active != nil {
			return false
		}
		t.pinUntil = nil
		t.stopTimer()
	}
	return t.scopeLost
}

func (t *Session) reapUnretainedLocked() {
	if t.exited() || t.stoppingLocked() || !t.unretained(time.Now()) {
		return
	}
	t.stopReason = "shell lifetime ended"
	go func() {
		if err := t.stopTerminal(); err != nil && t.logger != nil {
			t.logger.Error("could not stop unpinned shell", "error", err)
		}
	}()
}

func (t *Session) watchParent(parent *treeNode) {
	go func() {
		select {
		case <-parent.done:
			live, stopping := t.endScope(parent)
			if live && t.logger != nil {
				t.logger.Info("parent shell ended", "stopping", stopping)
			}
		case <-t.node.done:
		}
	}()
}

// ClaimOwner binds an authenticated owner's lifetime to this session. The
// caller validates the owner and signals OwnerEnded when its lease ends.
func (t *Session) ClaimOwner() bool {
	t.guard.Lock()
	if t.ownerClaimed || t.exited() || t.stoppingLocked() {
		t.guard.Unlock()
		return false
	}
	t.ownerClaimed = true
	t.guard.Unlock()
	return true
}

// OwnerEnded revokes the route and applies the session's retention policy.
func (t *Session) OwnerEnded() (live, stopping bool) {
	t.guard.Lock()
	defer t.guard.Unlock()
	live = !t.exited() && !t.stoppingLocked()
	t.scopeLost = true
	t.reapUnretainedLocked()
	return live, t.stoppingLocked()
}

func (t *Session) endScope(parent *treeNode) (live, stopping bool) {
	t.guard.Lock()
	if t.node.Parent() != parent {
		t.guard.Unlock()
		return false, false
	}
	live = !t.exited() && !t.stoppingLocked()
	if parent != nil {
		t.manager.forest.setParent(t.node, nil)
	}
	t.scopeLost = true
	t.reapUnretainedLocked()
	stopping = t.stoppingLocked()
	t.guard.Unlock()
	return live, stopping
}
