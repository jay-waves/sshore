//go:build !windows

package log

import "os"

func enableColor(file *os.File) (bool, func()) {
	return file != nil, func() {}
}
