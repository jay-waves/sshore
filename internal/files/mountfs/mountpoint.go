package mountfs

import (
	"runtime"

	"github.com/jay-waves/sshore/internal/sys"
)

// ResolveMountpoint resolves and validates an explicit mountpoint without creating it.
func ResolveMountpoint(path string) (string, error) {
	if !(runtime.GOOS == "windows" && len(path) == 2 && path[1] == ':') {
		var err error
		path, err = sys.Abs(path)
		if err != nil {
			return "", err
		}
	}
	return path, ValidateMountpoint(path)
}
