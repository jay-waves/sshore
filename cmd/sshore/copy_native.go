package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/jay-waves/sshore/internal/sys"
)

const nativeCopyService = "copy-native"

func runNativeCopy(ctx context.Context, o copyOptions, route options) (int, error) {
	if o.sources[0].stream || o.target.stream || o.checksum {
		return 2, usage("standard streams and --checksum require an SSH file transfer")
	}
	paths := make([]string, 0, len(o.sources)+1)
	for _, source := range o.sources {
		name := source.path
		if o.recursive && source.contentsOnly && name == "~" {
			name = "~/."
		}
		paths = append(paths, name)
	}
	paths = append(paths, o.target.path)
	if o.host != "" {
		req := remoteServiceRequest{Operation: nativeCopyService, Argv: paths}
		if o.recursive {
			req.Mode = "recursive"
		}
		return runRemoteProgram(ctx, route, req, strings.NewReader(""))
	}
	if len(o.ssh) != 0 {
		return 2, usage("local copies do not accept SSH options")
	}
	cmd, err := nativeCopyCommand(ctx, paths, o.recursive)
	if err != nil {
		return 1, err
	}
	return programResult(cmd.Run())
}

func nativeCopyCommand(ctx context.Context, paths []string, recursive bool) (*exec.Cmd, error) {
	if len(paths) < 2 || len(paths) > maxRequestItems+1 {
		return nil, usage("expected copy sources and target")
	}
	expanded := make([]string, len(paths))
	for i, name := range paths {
		if name == "" || strings.ContainsRune(name, 0) {
			return nil, fmt.Errorf("invalid copy path %q", name)
		}
		path, err := sys.ExpandHome(name)
		if err != nil {
			return nil, err
		}
		if i < len(paths)-1 && recursive && directoryContents(filepath.ToSlash(name)) &&
			!directoryContents(filepath.ToSlash(path)) {
			path += string(filepath.Separator) + "."
		}
		expanded[i] = path
	}
	cmd, err := systemCopyCommand(ctx, expanded, recursive)
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd, nil
}
