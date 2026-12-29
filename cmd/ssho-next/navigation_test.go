package main

import (
	"slices"
	"testing"
)

func TestNavigation(t *testing.T) {
	var stack navigation
	// Zero represents a detach, exit or unavailable return target.
	for i, step := range []struct {
		ready int
		want  navigation
	}{
		{1, navigation{1}}, {2, navigation{1, 2}}, {3, navigation{1, 2, 3}},
		{0, navigation{1, 2}}, {2, navigation{1, 2}},
		{4, navigation{1, 2, 4}}, {0, navigation{1, 2}},
		{3, navigation{1, 2, 3}}, {1, navigation{1}},
		{1, navigation{1}}, {0, nil}, {0, nil},
	} {
		if step.ready == 0 {
			stack.pop()
		} else {
			stack.visit(step.ready)
		}
		if !slices.Equal(stack, step.want) || stack.top() != step.want.top() {
			t.Fatalf("step %d: got %v, want %v", i, stack, step.want)
		}
	}
}
