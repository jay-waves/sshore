//go:build linux

package dev

import (
	"fmt"
	"sync"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/rawfile"
	"gvisor.dev/gvisor/pkg/tcpip/link/fdbased"
	"gvisor.dev/gvisor/pkg/tcpip/link/tun"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

type linuxDevice struct {
	stack.LinkEndpoint
	fd    int
	name  string
	close sync.Once
}

func openDevice(name string, mtu uint32) (networkDevice, error) {
	if len(name) >= unix.IFNAMSIZ {
		return nil, fmt.Errorf("interface name too long: %s", name)
	}
	fd, err := tun.Open(name)
	if err != nil {
		return nil, fmt.Errorf("create TUN: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = unix.Close(fd)
		}
	}()
	if mtu > 0 {
		if err := setDeviceMTU(name, mtu); err != nil {
			return nil, fmt.Errorf("set TUN MTU: %w", err)
		}
	}
	actualMTU, err := rawfile.GetMTU(name)
	if err != nil {
		return nil, fmt.Errorf("get TUN MTU: %w", err)
	}
	endpoint, err := fdbased.New(&fdbased.Options{
		FDs:                   []int{fd},
		MTU:                   actualMTU,
		EthernetHeader:        false,
		PacketDispatchMode:    fdbased.Readv,
		MaxSyscallHeaderBytes: 0,
	})
	if err != nil {
		return nil, fmt.Errorf("create TUN endpoint: %w", err)
	}
	cleanup = false
	return &linuxDevice{LinkEndpoint: endpoint, fd: fd, name: name}, nil
}

func (d *linuxDevice) Name() string { return d.name }
func (d *linuxDevice) Type() string { return "sshore" }
func (d *linuxDevice) Close() {
	d.close.Do(func() {
		d.LinkEndpoint.Close()
		_ = unix.Close(d.fd)
	})
}

func setDeviceMTU(name string, mtu uint32) error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq(name)
	if err != nil {
		return err
	}
	ifr.SetUint32(mtu)
	return unix.IoctlIfreq(fd, unix.SIOCSIFMTU, ifr)
}
