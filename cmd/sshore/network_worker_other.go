//go:build !linux

package main

import (
	"errors"
	"fmt"
	"net"
)

type linuxNetworkWorker struct{ done chan error }

func startLinuxNetworkWorker() (*linuxNetworkWorker, string, error) {
	return nil, "", errors.New("eBPF tunnel worker requires Linux")
}

func (*linuxNetworkWorker) stop()   {}
func (*linuxNetworkWorker) detach() {}

func runLinuxNetworkWorker([]string) (int, error) {
	return 2, errors.New("Linux network worker requires Linux")
}

func connectLinuxNetworkWorker(string, byte, string) (net.Conn, error) {
	return nil, fmt.Errorf("eBPF tunnel worker requires Linux")
}

func probeLinuxNetworkWorker() error { return fmt.Errorf("eBPF tunnel worker requires Linux") }

func closeLinuxNetworkWorker() error { return nil }
