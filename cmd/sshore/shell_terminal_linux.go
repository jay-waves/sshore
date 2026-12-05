package main

import (
	"fmt"
	"os"
)

func sameShellTerminal(pid int) bool {
	if pid <= 0 {
		return false
	}
	current, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	shell, err := os.Stat(fmt.Sprintf("/proc/%d/fd/0", pid))
	return err == nil && os.SameFile(current, shell)
}
