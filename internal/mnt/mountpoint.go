package mnt

import (
	"fmt"
	"path"
	"runtime"
	"strings"

	"github.com/jay-waves/sshore/internal/sys"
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

func mountDirectoryParts(name, root string, windows bool) ([]string, error) {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00\r\n:") {
		return nil, fmt.Errorf("invalid remote hostname %q", name)
	}
	root = strings.TrimPrefix(MirrorPath(root, windows), "/")
	if root == "" || root == "." {
		return []string{name}, nil
	}
	parts := strings.Split(root, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "\\\x00\r\n:") {
			return nil, fmt.Errorf("invalid remote root %q", root)
		}
	}
	return append([]string{name}, parts...), nil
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

// ResolveMountpoint resolves and validates an explicit mountpoint without creating it.
func ResolveMountpoint(path string, validate func(string) error) (string, error) {
	if !(runtime.GOOS == "windows" && len(path) == 2 && path[1] == ':') {
		var err error
		path, err = sys.Abs(path)
		if err != nil {
			return "", err
		}
	}
	if validate == nil {
		return "", fmt.Errorf("mountpoint validator is required")
	}
	return path, validate(path)
}
