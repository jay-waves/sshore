//go:build !linux && !windows

package main

// An unverified terminal must use its own client.
func sameShellTerminal(int) bool { return false }
