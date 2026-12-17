package mnt

import (
	"path"
	"strings"
)

// RootContains reports whether child is the same as or below parent.
// Windows remote paths compare without regard to case.
func RootContains(parent, child string, windowsPaths bool) bool {
	parent = path.Clean(parent)
	child = path.Clean(child)
	if windowsPaths {
		parent = strings.ToLower(parent)
		child = strings.ToLower(child)
	}
	if parent == "/" {
		return strings.HasPrefix(child, "/")
	}
	return parent == child || parent == "." || strings.HasPrefix(child, parent+"/")
}

// MirrorPath spells a Windows SFTP drive (/C:) as a local directory (/c).
func MirrorPath(wire string, windows bool) string {
	if windows {
		drive, rest, _ := strings.Cut(strings.TrimPrefix(wire, "/"), "/")
		if len(drive) == 2 && drive[1] == ':' && driveLetter(drive[0]) {
			return "/" + strings.ToLower(drive[:1]) + strings.TrimSuffix("/"+rest, "/")
		}
	}
	return wire
}

// WirePath resolves a path relative to the mirror into its SFTP path.
func WirePath(root, relative string, windows bool) string {
	if windows && root == "/" {
		drive, rest, _ := strings.Cut(strings.TrimPrefix(relative, "/"), "/")
		if len(drive) == 1 && driveLetter(drive[0]) {
			return path.Join("/"+drive+":", rest)
		}
	}
	return path.Join(root, relative)
}

func driveLetter(b byte) bool {
	return b|0x20 >= 'a' && b|0x20 <= 'z'
}
