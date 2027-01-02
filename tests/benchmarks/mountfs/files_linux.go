package mountfs

import (
	"os"
	"syscall"
)

const readOnlyVolume = syscall.EROFS

func openShared(path string) (*os.File, error) { return os.Open(path) }
