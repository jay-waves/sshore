package main

import (
	"bufio"
	"cmp"
	"context"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/jay-waves/sshore/internal/termui"
	gnet "github.com/shirou/gopsutil/v4/net"
	"github.com/shirou/gopsutil/v4/process"
	"golang.org/x/term"
)

type listenerRow struct {
	Protocol string
	Address  string
	Port     uint32
	PID      int32
	Process  string
}

type listenerList struct {
	Rows []listenerRow
}

func listListeners(ctx context.Context, host string, ssh []string) (listenerList, error) {
	if host == "" {
		return readLocalListeners(ctx)
	}
	stream, err := startDestinationService(ctx, host, ssh, remoteServiceRequest{Operation: "listeners"})
	if err != nil {
		return listenerList{}, err
	}
	defer stream.CloseAndWait()
	var listeners listenerList
	if err := readControlJSON(stream, &listeners); err != nil {
		return listenerList{}, err
	}
	return listeners, stream.Wait()
}

func readLocalListeners(ctx context.Context) (listenerList, error) {
	names := map[int32]string{}
	var rows []listenerRow
	sockets, err := gnet.ConnectionsWithContext(ctx, "inet4")
	if err != nil {
		return listenerList{}, err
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
	return listenerList{Rows: rows}, nil
}

func runPortList(a cliArguments) (int, error) {
	host, protocol := splitHostProtocol(a.operand(0))
	debugf("listing listening sockets: target=%s protocol=%s", host, protocol)
	if host != "" {
		if err := validateHostOperand("lsof", host); err != nil {
			return 2, err
		}
	}
	if host == "" && len(a.ssh) != 0 {
		return 2, usage("lsof SSH options require a host")
	}
	listeners, err := listListeners(context.Background(), host, a.ssh)
	if err != nil {
		debugf("listening socket query failed: target=%s error=%v", host, err)
		return 1, err
	}
	debugf("listening socket query complete: target=%s count=%d", host, len(listeners.Rows))
	rows := [][]termui.TableCell{{{Text: "PROTO"}, {Text: "PORT"}, {Text: "ADDRESS"}, {Text: "PID"}, {Text: "PROCESS"}}}
	for _, listener := range listeners.Rows {
		if listener.Protocol != protocol {
			continue
		}
		pid := "-"
		if listener.PID > 0 {
			pid = strconv.FormatInt(int64(listener.PID), 10)
		}
		rows = append(rows, []termui.TableCell{
			{Text: strings.ToUpper(listener.Protocol)}, {Text: strconv.FormatUint(uint64(listener.Port), 10)},
			{Text: listener.Address}, {Text: pid}, {Text: cmp.Or(listener.Process, "-")},
		})
	}
	width, _, _ := term.GetSize(int(os.Stdout.Fd()))
	out := bufio.NewWriter(os.Stdout)
	termui.WriteTable(out, rows, width, -1, termui.ColorEnabled(os.Stdout))
	if err := out.Flush(); err != nil {
		return 1, err
	}
	return 0, nil
}
