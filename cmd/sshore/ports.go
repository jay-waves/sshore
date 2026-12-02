package main

import (
	"bufio"
	"cmp"
	"context"
	"os"
	"strconv"
	"strings"

	"github.com/jay-waves/sshore/internal/ports"
	"github.com/jay-waves/sshore/internal/termui"
	"golang.org/x/term"
)

func listListeners(ctx context.Context, host string, ssh []string) (ports.ListenerSnapshot, error) {
	if host == "" || host == "here" {
		return ports.ReadListenerSnapshot(ctx)
	}
	stream, err := startHostService(ctx, host, ssh, remoteServiceRequest{Operation: "listeners"})
	if err != nil {
		return ports.ListenerSnapshot{}, err
	}
	defer stream.CloseAndWait()
	var snapshot ports.ListenerSnapshot
	if err := readControlJSON(stream, &snapshot); err != nil {
		return ports.ListenerSnapshot{}, err
	}
	return snapshot, stream.Wait()
}

func runPortList(a cliArguments) (int, error) {
	host := a.operand(0)
	if host == "origin" {
		return 2, usage("lp lists ports on this machine or an SSH host")
	}
	if host == "here" && len(a.ssh) > 0 {
		return 2, usage("lp SSH options require an SSH host")
	}
	snapshot, err := listListeners(context.Background(), host, a.ssh)
	if err != nil {
		return 1, err
	}
	rows := [][]termui.TableCell{{{Text: "PROTO"}, {Text: "PORT"}, {Text: "ADDRESS"}, {Text: "PID"}, {Text: "PROCESS"}}}
	for _, listener := range snapshot.Rows {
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
