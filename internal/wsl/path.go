package wsl

import "strings"

// ParseUNC recognizes a WSL UNC path and returns its distro and Linux path.
func ParseUNC(value string) (distro, linuxPath string, ok bool) {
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
