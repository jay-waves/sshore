package main

import (
	"bufio"
	"cmp"
	"context"
	"os"
	"strconv"
	"strings"

	"github.com/jay-waves/sshore/internal/termui"
	"golang.org/x/term"
)

func listListeners(ctx context.Context, host string, ssh []string) (listenerSnapshot, error) {
	if host == "" {
		return readListenerSnapshot(ctx)
	}
	stream, err := startHostService(ctx, options{host: host, ssh: ssh}, remoteServiceRequest{Operation: "listeners"})
	if err != nil {
		return listenerSnapshot{}, err
	}
	defer stream.CloseAndWait()
	var snapshot listenerSnapshot
	if err := readControlJSON(stream, &snapshot); err != nil {
		return listenerSnapshot{}, err
	}
	return snapshot, stream.Wait()
}

func runPortList(a cliArguments) (int, error) {
	host, protocol, err := parseImportProtocol(a.operand(0))
	if err != nil {
		return 2, err
	}
	if host != "" {
		if err := validateHostOperand("lsof", host); err != nil {
			return 2, err
		}
	}
	if host == "" && len(a.ssh) != 0 {
		return 2, usage("lsof SSH options require a host")
	}
	snapshot, err := listListeners(context.Background(), host, a.ssh)
	if err != nil {
		return 1, err
	}
	rows := [][]termui.TableCell{{{Text: "PROTO"}, {Text: "PORT"}, {Text: "ADDRESS"}, {Text: "PID"}, {Text: "PROCESS"}}}
	for _, listener := range snapshot.Rows {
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
