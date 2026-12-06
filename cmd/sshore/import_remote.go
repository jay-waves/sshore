package main

import (
	"fmt"
	"os"

	"github.com/jay-waves/sshore/internal/sys"
)

// runRemoteImport lets an attached remote shell ask the local client to import
// the shell's current directory. The existing mount approval flow chooses the
// local mountpoint and owns the exported filesystem task.
func runRemoteImport(parsed cliArguments) (int, error) {
	if len(parsed.operands) != 1 || parsed.operand(0) != "::" {
		return 2, usage("usage: ssho import ::")
	}
	if !currentShell().Hosted {
		return 2, usage("import :: is available from an attached remote shell")
	}
	if len(parsed.ssh) != 0 || len(parsed.values) != 0 {
		return 2, usage("import :: does not accept options")
	}

	request := parsed
	request.operands = []string{":.", "::"}
	op, err := remoteMountRequest(request)
	if err != nil {
		return 2, err
	}
	op.Path, err = sys.Abs(op.Path)
	if err != nil {
		return 1, err
	}
	info, err := os.Stat(op.Path)
	if err != nil {
		return 1, err
	}
	if !info.IsDir() {
		return 1, fmt.Errorf("import source must be a directory")
	}
	return requestOperations([]operation{op})
}
