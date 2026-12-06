package main

import (
	"cmp"
	"context"
	"slices"
	"syscall"

	gnet "github.com/shirou/gopsutil/v4/net"
	"github.com/shirou/gopsutil/v4/process"
)

type listenerRow struct {
	Protocol string
	Address  string
	Port     uint32
	PID      int32
	Process  string
}

type listenerSnapshot struct {
	Rows []listenerRow
}

func readListenerSnapshot(ctx context.Context) (listenerSnapshot, error) {
	names := map[int32]string{}
	var rows []listenerRow
	sockets, err := gnet.ConnectionsWithContext(ctx, "inet4")
	if err != nil {
		return listenerSnapshot{}, err
	}
	for _, socket := range sockets {
		var protocol string
		switch {
		case socket.Type == syscall.SOCK_STREAM && socket.Status == "LISTEN":
			protocol = "tcp"
		case socket.Type == syscall.SOCK_DGRAM && socket.Raddr.Port == 0:
			protocol = "udp"
		default:
			continue
		}
		address := socket.Laddr.IP
		if address == "*" { // lsof reports the IPv4 wildcard as "*" on macOS.
			address = "0.0.0.0"
		}
		if address != "127.0.0.1" && address != "0.0.0.0" {
			continue
		}
		name, ok := names[socket.Pid]
		if !ok && socket.Pid > 0 {
			if proc, err := process.NewProcessWithContext(ctx, socket.Pid); err == nil {
				name, _ = proc.NameWithContext(ctx)
			}
			names[socket.Pid] = name
		}
		rows = append(rows, listenerRow{protocol, address, socket.Laddr.Port, socket.Pid, name})
	}
	slices.SortFunc(rows, func(a, b listenerRow) int {
		return cmp.Or(cmp.Compare(a.Port, b.Port), cmp.Compare(a.Protocol, b.Protocol), cmp.Compare(a.Address, b.Address), cmp.Compare(a.PID, b.PID))
	})
	return listenerSnapshot{Rows: rows}, nil
}
