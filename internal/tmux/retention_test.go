package tmux

import (
	"testing"
	"time"
)

func TestExpiredPinKeepsActiveShellUntilDetach(t *testing.T) {
	var manager Manager
	parent, err := manager.Create(SessionConfig{ID: 1, Name: "parent"})
	if err != nil {
		t.Fatal(err)
	}
	child, err := manager.Create(SessionConfig{ID: 2, Name: "child", Parent: parent})
	if err != nil {
		t.Fatal(err)
	}
	if state := child.Snapshot(); state.ID != 2 || state.OwnerID != 1 {
		t.Fatalf("child identity = (%s, %s)", state.ID, state.OwnerID)
	}
	// Exercise retention with the parent marked as ended, independently of its watcher.
	parent.node.state.Store(uint32(nodeWithdrawn))
	defer parent.Close()
	defer child.Close()
	deadline := time.Now()
	child.pinUntil = &deadline
	child.active = new(Attachment)

	if child.unretained(deadline) {
		t.Fatal("parent exit and pin expiry stopped an active shell")
	}
	child.active = nil
	if !child.unretained(deadline) {
		t.Fatal("the expired pin kept the detached shell alive")
	}
}
