package localfs

import (
	"path"
	"path/filepath"
)

// DecodePath translates an SFTP path into a native filesystem path.
func DecodePath(p string) (string, error) {
	p = path.Clean(p)
	if path.IsAbs(p) {
		tmp := p[1:]

		if filepath.IsAbs(tmp) {
			// If the FromSlash without any starting slashes is absolute,
			// then we have a filepath encoded with a prefix '/'.
			// e.g. "/#s/boot" to "#s/boot"
			return tmp, nil
		}
	}

	return p, nil
}
