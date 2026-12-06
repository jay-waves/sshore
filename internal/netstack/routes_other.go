//go:build !linux && !windows

package netstack

import (
	"fmt"
	"net/netip"
)

func configureLocalAddress(name string, ip netip.Addr) error {
	return fmt.Errorf("virtual network imports are not supported on this platform")
}

func removeLocalAddress(name string, ip netip.Addr) {}

func addHostRoute(name string, hostIP netip.Addr) error {
	return fmt.Errorf("virtual network imports are not supported on this platform")
}

func removeHostRoute(name string, hostIP netip.Addr) {}
