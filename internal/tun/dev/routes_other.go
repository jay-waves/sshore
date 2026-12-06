//go:build !linux && !windows

package dev

import (
	"fmt"
	"net/netip"
)

func checkSubnet(prefix netip.Prefix) error {
	return fmt.Errorf("virtual network imports are not supported on this platform")
}

func configureSubnet(name string, prefix netip.Prefix) error {
	return checkSubnet(prefix)
}

func removeSubnet(name string, prefix netip.Prefix) {}
