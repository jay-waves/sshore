//go:build linux

package dev

import (
	"fmt"
	"net/netip"

	"github.com/vishvananda/netlink"
)

func checkSubnet(prefix netip.Prefix) error {
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: 0}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return fmt.Errorf("inspect IPv4 routes: %w", err)
	}
	for _, route := range routes {
		if route.Dst == nil || route.Dst.String() == "0.0.0.0/0" {
			continue
		}
		existing, err := netip.ParsePrefix(route.Dst.String())
		if err == nil && prefix.Overlaps(existing) {
			return fmt.Errorf("TUN subnet %s overlaps existing route %s", prefix, existing)
		}
	}
	return nil
}

func configureSubnet(name string, prefix netip.Prefix) error {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return err
	}
	address, err := netlink.ParseAddr(prefix.String())
	if err != nil {
		return err
	}
	if err := netlink.AddrAdd(link, address); err != nil {
		return fmt.Errorf("assign TUN subnet %s: %w", prefix, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		_ = netlink.AddrDel(link, address)
		return fmt.Errorf("bring TUN interface up: %w", err)
	}
	return nil
}

func removeSubnet(name string, prefix netip.Prefix) {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return
	}
	address, err := netlink.ParseAddr(prefix.String())
	if err == nil {
		_ = netlink.AddrDel(link, address)
	}
}
