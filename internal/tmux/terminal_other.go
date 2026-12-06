//go:build !linux && !windows

package tmux

func SameTerminal(int) bool { return false }
