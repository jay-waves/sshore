//go:build linux

package dev

import (
	"fmt"
	"sync"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/rawfile"
	"gvisor.dev/gvisor/pkg/tcpip/link/fdbased"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

type linuxDevice struct {
	stack.LinkEndpoint
	fd    int
	name  string
	close sync.Once
}

func openDevice(name string, mtu uint32) (networkDevice, error) {
	request, err := unix.NewIfreq(name)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open /dev/net/tun: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = unix.Close(fd)
		}
	}()
	// Never attach to an interface created by another process.
	request.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI | unix.IFF_TUN_EXCL)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, request); err != nil {
		return nil, fmt.Errorf("create TUN: %w", err)
	}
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
