package shell

import (
	"slices"
	"strings"
	"testing"
)

func TestManagedShellReplacesInheritedSession(t *testing.T) {
	id := strings.Repeat("a", 8)
	env := []string{
		"SSHO_ID=" + strings.Repeat("b", 8), "SSHO=" + strings.Repeat("c", 8),
		"SSHO_HOME=stale", "SSHO_STATE_DIR=stale", "KEEP=value",
	}
	want := []string{"KEEP=value", "SSHO_ID=" + id, "SSHO_HOME=/home/user/.ssho"}
	if got := LocalEnvironment(env, id, "/home/user/.ssho"); !slices.Equal(got, want) {
		t.Fatalf("local environment = %q, want %q", got, want)
	}
	if got := HostedEnvironment(env, id, "", "", "/home/user/.ssho"); !slices.Equal(got, want) {
		t.Fatalf("hosted environment = %q, want %q", got, want)
	}
}
