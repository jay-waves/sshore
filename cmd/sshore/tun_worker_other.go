//go:build !linux

package main

import (
	"errors"
	"net/netip"
)

var errReverseTunUnsupported = errors.New("reverse tunnels require a Linux host")

func runTunWorker([]string) (int, error) { return 2, errReverseTunUnsupported }
func closeTunWorker()                    {}

func serveReverseAgent(*stdioPipe, string, peerRecord, netip.Addr) error {
	return errReverseTunUnsupported
}
