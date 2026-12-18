package main

import (
	"fmt"
	"path"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"
)

// mountRootContains reports whether child is the same as or below parent.
// Windows remote paths compare without regard to case.
func mountRootContains(parent, child string, windowsPaths bool) bool {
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

// mountMirrorPath spells a Windows SFTP drive (/C:) as a local directory (/c).
func mountMirrorPath(wire string, windows bool) string {
	if windows {
		drive, rest, _ := strings.Cut(strings.TrimPrefix(wire, "/"), "/")
		if len(drive) == 2 && drive[1] == ':' && driveLetter(drive[0]) {
			return "/" + strings.ToLower(drive[:1]) + strings.TrimSuffix("/"+rest, "/")
		}
	}
	return wire
}

// mountWirePath resolves a path relative to the mirror into its SFTP path.
func mountWirePath(root, relative string, windows bool) string {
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

func validateMountName(name string) error {
	if name == "" || name == "." || name == ".." || !utf8.ValidString(name) || strings.ContainsAny(name, `/\:<>"|?*`) || strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return fmt.Errorf("unsafe filename %q", name)
	}
	for _, c := range name {
		if unicode.IsControl(c) {
			return fmt.Errorf("control character in filename")
		}
	}
	stem, _, _ := strings.Cut(name, ".")
	stem = strings.ToUpper(strings.TrimRight(stem, " "))
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return fmt.Errorf("reserved filename %q", name)
	}
	if (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) && strings.Contains("123456789¹²³", stem[3:]) && utf8.RuneCountInString(stem[3:]) == 1 {
		return fmt.Errorf("reserved filename %q", name)
	}
	return nil
}

func isMountManagementName(name string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(name, "n") || strings.EqualFold(name, ".ssho")
	}
	return name == "n" || name == ".ssho"
}
