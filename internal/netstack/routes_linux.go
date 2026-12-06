//go:build linux

package netstack

import (
	"fmt"
	"net"
	"net/netip"

	"github.com/vishvananda/netlink"
)

func configureLocalAddress(name string, ip netip.Addr) error {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return err
	}
	address, err := netlink.ParseAddr(ip.String() + "/32")
	if err != nil {
		return err
	}
	if err := netlink.AddrAdd(link, address); err != nil {
		return fmt.Errorf("assign TUN address %s: %w", ip, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		netlink.AddrDel(link, address)
		return fmt.Errorf("bring TUN interface up: %w", err)
	}
	return nil
}

func removeLocalAddress(name string, ip netip.Addr) {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return
	}
	address, err := netlink.ParseAddr(ip.String() + "/32")
	if err == nil {
		_ = netlink.AddrDel(link, address)
	}
}

func addHostRoute(name string, hostIP netip.Addr) error {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return err
	}
	destination := net.IPNet{IP: net.IP(hostIP.AsSlice()), Mask: net.CIDRMask(32, 32)}
	if err := netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Dst: &destination, Scope: netlink.SCOPE_LINK}); err != nil {
		return fmt.Errorf("route %s through TUN: %w", hostIP, err)
	}
	return nil
}

func removeHostRoute(name string, hostIP netip.Addr) {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return
	}
	destination := net.IPNet{IP: net.IP(hostIP.AsSlice()), Mask: net.CIDRMask(32, 32)}
	_ = netlink.RouteDel(&netlink.Route{LinkIndex: link.Attrs().Index, Dst: &destination, Scope: netlink.SCOPE_LINK})
}
