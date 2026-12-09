//go:build !linux

package main

import (
	"errors"
	"net"
)

var errReverseTunUnsupported = errors.New("eBPF tunnel worker requires Linux")

func startReverseTun(_, _ string) (int, error) {
	return 1, errReverseTunUnsupported
}

func connectReverseTun(_, _ string) (net.Conn, error) {
	return nil, errReverseTunUnsupported
}
