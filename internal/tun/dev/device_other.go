//go:build !linux && !windows

package dev

import (
	"fmt"
)

func openDevice(name string, mtu uint32) (networkDevice, error) {
	return nil, fmt.Errorf("TUN devices are unsupported on this platform")
}
