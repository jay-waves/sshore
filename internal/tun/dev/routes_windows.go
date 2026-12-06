//go:build windows

package dev

import (
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func configureLocalAddress(name string, ip netip.Addr) (result error) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return err
	}
	output, err := exec.Command("netsh.exe", "interface", "ipv4", "add", "address",
		"name="+name, "address="+ip.String(), "mask=255.255.255.255", "store=active").CombinedOutput()
	if err != nil {
		return fmt.Errorf("assign TUN address %s: %w: %s", ip, err, output)
	}
	defer func() {
		if result != nil {
			removeLocalAddress(name, ip)
		}
	}()
	row := windows.MibUnicastIpAddressRow{InterfaceIndex: uint32(iface.Index)}
	// Windows stores either address family in the same SOCKADDR_INET union.
	*(*windows.RawSockaddrInet4)(unsafe.Pointer(&row.Address)) = windows.RawSockaddrInet4{
		Family: windows.AF_INET,
		Addr:   ip.As4(),
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := windows.GetUnicastIpAddressEntry(&row); err != nil {
			return fmt.Errorf("query TUN address %s: %w", ip, err)
		}
		if row.DadState == windows.IpDadStatePreferred && row.SkipAsSource == 0 {
			return nil
		}
		if row.DadState != windows.IpDadStateTentative || time.Now().After(deadline) {
			return fmt.Errorf("TUN address %s is unavailable as a source address (DAD state %d)", ip, row.DadState)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func removeLocalAddress(name string, ip netip.Addr) {
	_, _ = exec.Command("netsh.exe", "interface", "ipv4", "delete", "address",
		"name="+name, "address="+ip.String(), "store=active").CombinedOutput()
}

func addHostRoute(name string, hostIP netip.Addr) error {
	output, err := exec.Command("netsh.exe", "interface", "ipv4", "add", "route",
		"prefix="+hostIP.String()+"/32", "interface="+name, "store=active").CombinedOutput()
	if err != nil {
		return fmt.Errorf("route %s through TUN: %w: %s", hostIP, err, output)
	}
	return nil
}

func removeHostRoute(name string, hostIP netip.Addr) {
	_, _ = exec.Command("netsh.exe", "interface", "ipv4", "delete", "route",
		"prefix="+hostIP.String()+"/32", "interface="+name, "store=active").CombinedOutput()
}
