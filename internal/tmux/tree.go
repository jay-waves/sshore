// Package tmux manages terminal ownership for shells and programs.
package tmux

import (
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
)

var ErrEnded = errors.New("session is exiting")
var ErrParentRequired = errors.New("enter this shell from its parent")

// A treeNode participates in a forest.
type treeNode struct {
	id       string
	done     chan struct{}
	parent   atomic.Pointer[treeNode]
	state    atomic.Uint32
	session  *Session
	children map[*treeNode]struct{}
}

type nodeState uint32

const (
	nodeLive nodeState = iota
	nodeWithdrawn
	nodeClosing
)

func (n *treeNode) label() string     { return n.id[:min(6, len(n.id))] }
func (n *treeNode) Parent() *treeNode { return n.parent.Load() }
func (n *treeNode) Ended() bool       { return nodeState(n.state.Load()) != nodeLive }

// A forest serializes changes to parent edges and reservations. The caller
// serializes the lifetime of each node with its own task lock.
type forest struct {
	mu     sync.Mutex
	claims map[string]*reservation
}

type reservationState uint8

const (
	reservationInput reservationState = iota
	reservationHeld
	reservationInputHeld
)

type reservation struct {
	node  *treeNode
	key   string
	state reservationState
}

func (f *forest) setParent(node, parent *treeNode) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setParentLocked(node, parent)
}

func (f *forest) setParentLocked(node, parent *treeNode) {
	if old := node.Parent(); old != nil {
		delete(old.children, node)
	}
	if parent != nil {
		if parent.children == nil {
			parent.children = make(map[*treeNode]struct{})
		}
		parent.children[node] = struct{}{}
	}
	node.parent.Store(parent)
}

func (f *forest) children(node *treeNode) []*Session {
	f.mu.Lock()
	defer f.mu.Unlock()
	children := make([]*Session, 0, len(node.children))
	for child := range node.children {
		children = append(children, child.session)
	}
	return children
}

func liveParent(node *treeNode) *treeNode {
	if parent := node.Parent(); parent != nil && !parent.Ended() {
		return parent
	}
	return nil
}

func root(node *treeNode) *treeNode {
	for parent := liveParent(node); parent != nil; parent = liveParent(node) {
		node = parent
	}
	return node
}

func onPath(node, ancestor *treeNode) bool {
	for ; node != nil; node = liveParent(node) {
		if node == ancestor {
			return true
		}
	}
	return false
}

type attachmentReservation struct {
	claim, source     *reservation
	parent, oldParent *treeNode
	adopted           bool
}

// finishAttach commits the reservation or gives the tree back to its previous owner.
func (f *forest) finishAttach(r *attachmentReservation, commit bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !commit || liveParent(r.claim.node) != r.parent {
		if node := r.claim.node; r.adopted && node.Parent() == r.parent {
			f.setParentLocked(node, r.oldParent)
		}
		delete(f.claims, r.claim.key)
		return false
	}
	if source := r.source; !r.adopted && source != nil && source.node == r.claim.node && f.claims[source.key] == source {
		delete(f.claims, source.key)
	}
	return true
}

// canAttach runs under the forest lock and must not take another lock.
func (f *forest) reserve(node *treeNode, key string, canAttach func() bool) (*attachmentReservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !canAttach() || node.Ended() {
		return nil, ErrEnded
	}
	parent := liveParent(node)
	var source *reservation
	if key != "" {
		claim := f.claims[key]
		if claim == nil || claim.state != reservationHeld {
			return nil, errors.New("parent terminal reservation expired or is in use")
		}
		source = claim
	}
	var sourceNode *treeNode
	if source != nil {
		sourceNode = source.node
	}
	if sourceNode != nil && sourceNode != node && onPath(sourceNode, node) {
		return nil, errors.New("target is an ancestor of the current shell")
	}
	if sourceNode != node && parent != nil && parent != sourceNode {
		return nil, fmt.Errorf("%w %s", ErrParentRequired, parent.label())
	}
	adopt := sourceNode != nil && sourceNode != node && parent == nil
	targetRoot := root(node)
	var sourceRoot *treeNode
	if sourceNode != nil {
		sourceRoot = root(sourceNode)
	}
	for _, claim := range f.claims {
		if sourceNode != nil && claim.state == reservationHeld && onPath(sourceNode, claim.node) {
			continue
		}
		if r := root(claim.node); r == targetRoot || r == sourceRoot {
			return nil, fmt.Errorf("shell tree is in use at %s", claim.node.label())
		}
	}
	claim := &reservation{node: node, key: rand.Text(), state: reservationInput}
	if f.claims == nil {
		f.claims = make(map[string]*reservation)
	}
	f.claims[claim.key] = claim
	r := &attachmentReservation{claim: claim, source: source, parent: parent, oldParent: node.Parent(), adopted: adopt}
	if adopt {
		f.setParentLocked(node, sourceNode)
		r.parent = sourceNode
	}
	return r, nil
}

func (f *forest) waiting(node *treeNode) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, claim := range f.claims {
		if claim.node == node && claim.state != reservationInput || claim.node != node && onPath(claim.node, node) {
			return true
		}
	}
	return false
}

func (f *forest) end(node *treeNode, next nodeState) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	previous := nodeState(node.state.Load())
	switch {
	case previous == nodeLive && (next == nodeWithdrawn || next == nodeClosing):
	case previous == nodeWithdrawn && next == nodeClosing:
	default:
		return false
	}
	if previous == nodeLive {
		for key, claim := range f.claims {
			if claim.node == node {
				delete(f.claims, key)
			}
		}
	}
	node.state.Store(uint32(next))
	return true
}

func (f *forest) releaseInput(claim *reservation) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if claim.state == reservationInputHeld {
		claim.state = reservationHeld
	} else {
		delete(f.claims, claim.key)
	}
}

// hold retains the reservation after the input connection closes. The returned
// function releases it when the authenticated hold connection closes.
func (f *forest) hold(node *treeNode, key string) (release func(), ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	claim := f.claims[key]
	if claim == nil || claim.node != node || claim.state != reservationInput {
		return nil, false
	}
	claim.state = reservationInputHeld
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if claim.state == reservationInputHeld {
			claim.state = reservationInput
		} else {
			delete(f.claims, key)
		}
	}, true
}
