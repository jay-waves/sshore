//go:build !linux

package main

import (
	"errors"
	"fmt"
	"net"
)

type linuxTunWorker struct{ done chan error }

func startLinuxTunWorker() (*linuxTunWorker, string, error) {
	return nil, "", errors.New("eBPF tunnel worker requires Linux")
}

func (*linuxTunWorker) stop()   {}
func (*linuxTunWorker) detach() {}

func runLinuxTunWorkerProcess([]string) (int, error) {
	return 2, errors.New("Linux tunnel worker requires Linux")
}

func connectLinuxTunWorker(linuxTunWorkerRequest) (net.Conn, error) {
	return nil, fmt.Errorf("eBPF tunnel worker requires Linux")
}

func probeLinuxTunWorker() error { return fmt.Errorf("eBPF tunnel worker requires Linux") }

func closeLinuxTunWorker() error { return nil }
