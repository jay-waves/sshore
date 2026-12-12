//go:build testclock

package main

import "time"

const (
	heartbeatInterval = 250 * time.Millisecond
	heartbeatTimeout  = time.Second
	reconnectDelay    = 250 * time.Millisecond
)
