//go:build !testclock

package main

import "time"

const (
	heartbeatInterval = 20 * time.Second
	heartbeatTimeout  = 75 * time.Second
	reconnectDelay    = time.Second
)
