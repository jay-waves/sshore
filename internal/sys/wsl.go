package sys

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// WSLMountPath resolves a WSL share and verifies that it is an accessible directory.
func WSLMountPath(ctx context.Context, distro, remote string) (string, error) {
	unc, err := wslUNCPath(ctx, distro, remote)
	if err != nil {
		return "", fmt.Errorf("resolve WSL mount path: %w", err)
	}
	info, err := os.Stat(unc)
	if err != nil {
		return "", fmt.Errorf("access WSL path %q: %w", unc, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("WSL mount path %q is not a directory", unc)
	}
	return unc, nil
}

// ParseWSLUNC recognizes a WSL UNC path and returns its distro and Linux path.
func ParseWSLUNC(value string) (distro, linuxPath string, ok bool) {
	value = strings.TrimSuffix(value, ":")
	native := strings.ReplaceAll(value, "/", `\`)
	var rest string
	for _, prefix := range []string{`\\wsl.localhost\`, `\\wsl$\`} {
		if strings.HasPrefix(strings.ToLower(native), strings.ToLower(prefix)) {
			rest = native[len(prefix):]
			break
		}
	}
	if rest == "" {
		return "", "", false
	}
	distro, tail, _ := strings.Cut(rest, `\`)
	if distro == "" || strings.ContainsAny(distro, ":\x00\r\n") {
		return "", "", false
	}
	if tail == "" {
		return distro, "/", true
	}
	return distro, "/" + strings.ReplaceAll(tail, `\`, "/"), true
}
