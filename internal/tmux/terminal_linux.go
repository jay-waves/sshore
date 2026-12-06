//go:build linux

package tmux

import (
	"fmt"
	"os"
)

func SameTerminal(pid int) bool {
	if pid <= 0 {
		return false
	}
	current, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	processTerminal, err := os.Stat(fmt.Sprintf("/proc/%d/fd/0", pid))
	return err == nil && os.SameFile(current, processTerminal)
}
