//go:build windows

package netstack

import (
	"fmt"
	"net"
	"net/netip"
	"os/exec"
)

func configureLocalAddress(name string, ip netip.Addr) error {
	output, err := exec.Command("netsh.exe", "interface", "ipv4", "add", "address",
		"name="+name, "address="+ip.String(), "mask=255.255.255.255", "store=active").CombinedOutput()
	if err != nil {
		return fmt.Errorf("assign TUN address %s: %w: %s", ip, err, output)
	}
	return nil
}

func removeLocalAddress(name string, ip netip.Addr) {
	_, _ = exec.Command("netsh.exe", "interface", "ipv4", "delete", "address",
		"name="+name, "address="+ip.String(), "store=active").CombinedOutput()
}

func addHostRoute(name string, hostIP netip.Addr) error {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return err
	}
	output, err := exec.Command("netsh.exe", "interface", "ipv4", "add", "route",
		"prefix="+hostIP.String()+"/32", "interface="+fmt.Sprint(iface.Index), "store=active").CombinedOutput()
	if err != nil {
		return fmt.Errorf("route %s through TUN: %w: %s", hostIP, err, output)
	}
	return nil
}

func removeHostRoute(name string, hostIP netip.Addr) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return
	}
	_, _ = exec.Command("netsh.exe", "interface", "ipv4", "delete", "route",
		"prefix="+hostIP.String()+"/32", "interface="+fmt.Sprint(iface.Index), "store=active").CombinedOutput()
}
