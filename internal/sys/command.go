package sys

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf16"
)

// EnvValue reads the last matching environment entry using the target platform's case rules.
func EnvValue(env []string, name string) string {
	for _, entry := range slices.Backward(env) {
		key, value, ok := strings.Cut(entry, "=")
		if ok && (key == name || runtime.GOOS == "windows" && strings.EqualFold(key, name)) {
			return value
		}
	}
	return ""
}

// ValidStartupPath accepts absolute and explicitly relative paths on either supported OS.
func ValidStartupPath(path string) bool {
	if len(path) > 4096 || strings.ContainsAny(path, "\x00\r\n") {
		return false
	}
	for _, prefix := range []string{"/", `\\`, "./", "../", `.\`, `..\`} {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return len(path) >= 3 && strings.ContainsRune("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz", rune(path[0])) &&
		path[1] == ':' && (path[2] == '/' || path[2] == '\\')
}

// ResolveStartupDirectory resolves a validated path using the target OS.
func ResolveStartupDirectory(base, directory string) (string, error) {
	if directory == "" {
		return base, nil
	}
	if !ValidStartupPath(directory) {
		return "", fmt.Errorf("invalid startup directory %q", directory)
	}
	if filepath.IsAbs(directory) {
		return filepath.Clean(directory), nil
	}
	relative := filepath.ToSlash(directory)
	if strings.HasPrefix(relative, "./") || strings.HasPrefix(relative, "../") {
		return filepath.Join(base, directory), nil
	}
	return "", fmt.Errorf("startup directory %q must be absolute or explicitly relative on the target", directory)
}

// QuotePOSIX quotes one argument for a POSIX shell.
func QuotePOSIX(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

// PowerShellCommand carries script text through either cmd.exe or PowerShell.
func PowerShellCommand(script string) string {
	return "powershell.exe -NoProfile -NonInteractive -OutputFormat Text -EncodedCommand " + EncodePowerShell(script)
}

func EncodePowerShell(script string) string {
	units := utf16.Encode([]rune(script))
	buf := make([]byte, len(units)*2)
	for i, unit := range units {
		binary.LittleEndian.PutUint16(buf[2*i:], unit)
	}
	return base64.StdEncoding.EncodeToString(buf)
}
