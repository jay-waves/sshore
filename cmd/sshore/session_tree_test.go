package main

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestWithdrawnSessionCanBeCompletedOnce(t *testing.T) {
	var tree forest
	node := &treeNode{done: make(chan struct{})}
	if !tree.end(node, nodeWithdrawn) || !node.Ended() {
		t.Fatal("live session was not withdrawn")
	}
	if tree.end(node, nodeWithdrawn) {
		t.Fatal("session was withdrawn twice")
	}
	if !tree.end(node, nodeClosing) {
		t.Fatal("withdrawn session could not claim completion")
	}
	if tree.end(node, nodeClosing) {
		t.Fatal("completion was claimed twice")
	}
	if tree.end(node, nodeWithdrawn) {
		t.Fatal("completion regressed to withdrawn")
	}
}

func TestFailedAdoptionLeavesParentReservationAvailable(t *testing.T) {
	var tree forest
	attach := func(node *treeNode, key string, canAttach func() bool, activate func(*reservation) error) (*treeNode, error) {
		r, err := tree.reserve(node, key, canAttach)
		if err != nil {
			return nil, err
		}
		err = activate(r.claim)
		if !tree.finishAttach(r, err == nil) && err == nil {
			err = errSessionUnavailable
		}
		if r.adopted {
			return r.parent, err
		}
		return nil, err
	}
	parent, target := &treeNode{id: "parent"}, &treeNode{id: "target"}
	allow := func() bool { return true }
	var parentClaim *reservation
	if _, err := attach(parent, "", allow, func(claim *reservation) error {
		parentClaim = claim
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	release, ok := tree.hold(parent, parentClaim.key)
	if !ok {
		t.Fatal("could not reserve the parent's terminal")
	}
	if parentClaim.state != reservationInputHeld {
		t.Fatalf("held active claim state = %v", parentClaim.state)
	}
	defer release()
	tree.releaseInput(parentClaim)
	if parentClaim.state != reservationHeld {
		t.Fatalf("detached held claim state = %v", parentClaim.state)
	}

	failure := errors.New("terminal setup failed")
	if _, err := attach(target, parentClaim.key, allow, func(*reservation) error {
		return failure
	}); !errors.Is(err, failure) {
		t.Fatalf("failed attachment returned %v", err)
	}
	if target.Parent() != nil || !tree.waiting(parent) {
		t.Fatal("failed attachment changed the tree or consumed the parent's reservation")
	}
	var childClaim *reservation
	adopted, err := attach(target, parentClaim.key, allow, func(claim *reservation) error {
		childClaim = claim
		return nil
	})
	if err != nil || adopted != parent || target.Parent() != parent || !tree.waiting(parent) {
		t.Fatalf("adoption did not suspend the parent: %v", err)
	}
	if childClaim.state != reservationInput || parentClaim.state != reservationHeld {
		t.Fatalf("active child/held parent states = %v/%v", childClaim.state, parentClaim.state)
	}
	if _, err := attach(parent, parentClaim.key, allow, func(*reservation) error {
		t.Fatal("parent received input during the child's attachment")
		return nil
	}); err == nil {
		t.Fatal("parent's reservation was accepted while its child owned input")
	}
	tree.releaseInput(childClaim)
	if _, err := attach(parent, parentClaim.key, allow, func(*reservation) error { return nil }); err != nil {
		t.Fatalf("parent could not resume after child detach: %v", err)
	}
	if tree.waiting(parent) {
		t.Fatal("resume retained the old reservation")
	}
}

func TestShellStartupExpiresWithoutAttachment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var manager sessionManager
		s, err := manager.Create(sessionConfig{StartTimeout: 30 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		time.Sleep(29 * time.Second)
		select {
		case <-s.Done():
			t.Fatal("expired before startup deadline")
		default:
		}
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-s.Done():
		default:
			t.Fatal("unused shell did not expire")
		}
	})
}
