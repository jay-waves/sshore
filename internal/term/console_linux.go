package term

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func SameTerminal(pid int) bool {
	if pid <= 0 {
		return false
	}
	current, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	other, err := os.Stat(fmt.Sprintf("/proc/%d/fd/0", pid))
	return err == nil && os.SameFile(current, other)
}

func FlushInput() error {
	return unix.IoctlSetInt(int(os.Stdin.Fd()), unix.TCFLSH, unix.TCIFLUSH)
}
