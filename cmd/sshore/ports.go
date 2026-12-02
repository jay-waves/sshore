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
	if host == "" {
		return ports.ReadListenerSnapshot(ctx)
	}
	stream, err := startHostService(ctx, options{host: host, ssh: ssh}, remoteServiceRequest{Operation: "listeners"})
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
	snapshot, err := listListeners(context.Background(), a.operand(0), a.ssh)
	if err != nil {
		return 1, err
	}
	includeUDP := a.has("--udp")
	rows := [][]termui.TableCell{{{Text: "PROTO"}, {Text: "PORT"}, {Text: "ADDRESS"}, {Text: "PID"}, {Text: "PROCESS"}}}
	for _, listener := range snapshot.Rows {
		if listener.Protocol == "udp" && !includeUDP {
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
