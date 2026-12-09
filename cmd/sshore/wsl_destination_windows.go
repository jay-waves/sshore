//go:build windows

package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/jay-waves/sshore/internal/wsl"
)

func wslDisplayAddress(ctx context.Context, distro string) string {
	config, err := wsl.GetConfiguration(distro)
	if err != nil {
		return distro
	}
	uid := fmt.Sprint(config.DefaultUID)
	var stdout, stderr bytes.Buffer
	if code, runErr := wsl.Run(ctx, distro, "getent passwd "+uid, strings.NewReader(""), &stdout, &stderr); runErr == nil && code == 0 {
		if entry, _, ok := strings.Cut(strings.TrimSpace(stdout.String()), ":"); ok && entry != "" {
			uid = entry
		}
	}
	ip, err := wsl.IPv4Address(ctx, distro)
	if err != nil || ip == "" {
		return uid + "@" + distro
	}
	return uid + "@" + ip
}
