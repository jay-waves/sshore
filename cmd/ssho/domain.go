package main

import "slices"

// A domain owns a nonempty stack. Only its bottom may be a screen.
// back is a weak ID: it never participates in destruction or expiry.
type domain struct {
	stack []*shell
	back  uint32
	owner *frontend
}

func (d *domain) top() *shell      { return d.stack[len(d.stack)-1] }
func (d *domain) persistent() bool { return d.stack[0].screen }

func (d *domain) push(s *shell) {
	s.domain = d
	d.stack = append(d.stack, s)
}

// Cut at s, including s. No link is created across the cut.
func (s *shell) cut() *domain {
	d := s.domain
	i := slices.Index(d.stack, s)
	if i == 0 {
		d.back = 0
		return d
	}
	tail := &domain{owner: d.owner, stack: slices.Clone(d.stack[i:])}
	d.stack = slices.Delete(d.stack, i, len(d.stack))
	for _, item := range tail.stack {
		item.domain = tail
	}
	return tail
}

// Never fall through a missing return target to a more distant ancestor.
func (w *workspace) previous(s *shell) *shell {
	i := slices.Index(s.stack, s)
	if i > 0 {
		return s.stack[i-1]
	}
	return w.shells[s.back]
}

// A manual switch to a lower frame suspends the suffix independently.
// A screen keeps its own lifetime when entered from a different domain.
func (w *workspace) link(from, to *shell) {
	if from == nil {
		return
	}
	if from.domain == to.domain {
		to.stack[slices.Index(to.stack, to)+1].cut()
		return
	}
	if from.back == to.id {
		from.back = 0
		return
	}
	// Remove stale incoming returns before using this stack in a new route.
	for _, s := range w.shells {
		if target := w.shells[s.back]; target != nil && target.domain == to.domain {
			s.back = 0
		}
	}
	if to.persistent() {
		to.back = from.id
		return
	}
	for _, item := range to.stack {
		from.push(item)
	}
}
