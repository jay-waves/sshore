//go:build testclock

package main

import "time"

// The integration daemon expires silent peers before the regular client sends its first pulse.
const (
	heartbeatInterval = 250 * time.Millisecond
	heartbeatTimeout  = time.Second
	reconnectDelay    = 250 * time.Millisecond
)
