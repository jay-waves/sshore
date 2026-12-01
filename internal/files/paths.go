// Package files defines the path rules and SFTP limits shared by copy and mount.
package files

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

type DirectoryReader func(context.Context, string) ([]fs.DirEntry, error)

func ValidateName(name string) error {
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

// ExpandRemoteHome interprets a home prefix using the SSH peer's SFTP path.
func ExpandRemoteHome(name, home string) (string, error) {
	if name != "~" && !strings.HasPrefix(name, "~/") {
		return name, nil
	}
	if !path.IsAbs(home) || strings.ContainsRune(home, 0) {
		return "", fmt.Errorf("remote home directory is unavailable")
	}
	if name == "~" {
		return home, nil
	}
	return strings.TrimRight(home, "/") + name[1:], nil
}
