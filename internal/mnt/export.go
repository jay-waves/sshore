package mnt

import (
	"runtime"
	"strings"
)

func IsMountManagementName(name string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(name, "n") || strings.EqualFold(name, ".ssho")
	}
	return name == "n" || name == ".ssho"
}
