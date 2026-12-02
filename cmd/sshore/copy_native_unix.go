//go:build !windows

package main

import (
	"context"
	"os/exec"
	"strings"
)

func systemCopyCommand(ctx context.Context, paths []string, recursive bool) (*exec.Cmd, error) {
	// A closed stdin declines overwrite prompts. Some native cp versions
	// skip an entire existing directory with -n instead of merging it.
	args := []string{"-i"}
	if recursive {
		args = append(args, "-R")
		for i, name := range paths[:len(paths)-1] {
			if strings.HasSuffix(name, "/") {
				paths[i] += "."
			}
		}
	}
	args = append(args, "--")
	return exec.CommandContext(ctx, "cp", append(args, paths...)...), nil
}
