package main

import (
	"slices"
	"strings"
	"testing"
)

func TestManagedShellReplacesInheritedSessionID(t *testing.T) {
	uid := strings.Repeat("a", 8)
	env := []string{
		"SSHO=" + strings.Repeat("b", 8), "SSHORE=" + strings.Repeat("c", 8), "KEEP=value",
	}
	for _, got := range [][]string{
		localShellEnvironment(env, taskNumber(uid)),
		hostedShellEnvironment(env, uid, "", ""),
	} {
		if !slices.Equal(got, []string{"KEEP=value", "SSHO=" + uid}) {
			t.Fatalf("managed environment = %q", got)
		}
	}
	t.Setenv("SSHO", uid)
	if got := shellIDFromEnvironment(); got != taskNumber(uid) {
		t.Fatalf("shell identity = %q", got)
	}
}
