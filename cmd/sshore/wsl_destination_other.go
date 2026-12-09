//go:build !windows

package main

import "context"

func wslDisplayAddress(_ context.Context, distro string) string { return distro }
