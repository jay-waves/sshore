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

func checkSubnet(prefix netip.Prefix) error {
	var table *windows.MibIpForwardTable2
	if err := windows.GetIpForwardTable2(windows.AF_INET, &table); err != nil {
		return fmt.Errorf("inspect IPv4 routes: %w", err)
	}
	defer windows.FreeMibTable(unsafe.Pointer(table))
	for _, row := range table.Rows() {
		dst := row.DestinationPrefix
		if dst.PrefixLength == 0 {
			continue
		}
		address := (*windows.RawSockaddrInet4)(unsafe.Pointer(&dst.Prefix))
		existing := netip.PrefixFrom(netip.AddrFrom4(address.Addr), int(dst.PrefixLength))
		if prefix.Overlaps(existing) {
			return fmt.Errorf("TUN subnet %s overlaps existing route %s", prefix, existing)
		}
	}
	return nil
}

func configureSubnet(name string, prefix netip.Prefix) (result error) {
	ip := prefix.Addr()
	mask := net.IP(net.CIDRMask(prefix.Bits(), 32)).String()
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return err
	}
	output, err := exec.Command("netsh.exe", "interface", "ipv4", "add", "address",
		"name="+name, "address="+ip.String(), "mask="+mask, "store=active").CombinedOutput()
	if err != nil {
		return fmt.Errorf("assign TUN address %s: %w: %s", ip, err, output)
	}
	defer func() {
		if result != nil {
			removeSubnet(name, prefix)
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

func removeSubnet(name string, prefix netip.Prefix) {
	_, _ = exec.Command("netsh.exe", "interface", "ipv4", "delete", "address",
		"name="+name, "address="+prefix.Addr().String(), "store=active").CombinedOutput()
}
