//go:build !linux

package sys

func DelegateDaemonScope() error { return nil }
