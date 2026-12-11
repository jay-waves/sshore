package shell

import (
	"context"
	"slices"
	"testing"
)

func TestBuildSharedProcess(t *testing.T) {
	env := []string{"PATH=/bin", "SHELL=sh", "KEEP=value"}
	argv := []string{"printf", "%s", "a b"}
	process, err := Build(env, "", "/work", argv, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if process.Program != "sh" || len(process.Args) != 2 || process.Args[0] != "-c" || process.Dir != "/work" || !slices.Equal(process.Env, env) {
		t.Fatalf("Build() = %#v; want a shell command with env %q and dir %q", process, env, "/work")
	}
	cmd := process.ExecCommand(context.Background())
	if len(cmd.Args) != len(process.Args)+1 || cmd.Args[0] != process.Program || !slices.Equal(cmd.Args[1:], process.Args) || cmd.Dir != process.Dir || !slices.Equal(cmd.Env, process.Env) {
		t.Fatalf("ExecCommand() = %#v; does not preserve launch description", cmd)
	}
}
