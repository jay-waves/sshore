package main

import (
	"bufio"
	"context"
	"errors"
	"os"
	"strconv"

	"github.com/jay-waves/sshore/internal/ports"
	"github.com/jay-waves/sshore/internal/termui"
)

func browseListeners(ctx context.Context, host string, ssh []string) (ports.ListenerSnapshot, error) {
	if host == "here" {
		return ports.ReadListenerSnapshot(ctx)
	}
	stream, err := startHostService(ctx, host, ssh, remoteServiceRequest{Operation: "listeners"})
	if err != nil {
		return ports.ListenerSnapshot{}, err
	}
	defer stream.CloseAndWait()
	var rows ports.ListenerSnapshot
	if err := readControlJSON(bufio.NewReader(stream), &rows); err != nil {
		return ports.ListenerSnapshot{}, err
	}
	return rows, stream.Wait()
}

func runPortBrowser(a cliArguments) (int, error) {
	host := a.operand(0)
	if host == "origin" {
		return 2, usage("browse here or an SSH host")
	}
	if host == "here" && len(a.ssh) > 0 {
		return 2, usage("lp SSH options require an SSH host")
	}
	attached := os.Getenv("SSHORE_SOCKET") != ""
	if !termui.HasLocalTerminal() {
		return 1, errors.New("lp requires an interactive terminal; use sshore forward in scripts")
	}
	if attached && host == "" {
		return 0, requestOperations([]operation{{Kind: "lp"}})
	}
	peer := ""
	if host == "" {
		host = "here"
	} else if !attached && host != "here" {
		peer = "here"
	}
	selected, err := termui.PickPorts(host, peer, maxRequestItems, func(ctx context.Context, host string) (ports.ListenerSnapshot, error) {
		return browseListeners(ctx, host, a.ssh)
	})
	if errors.Is(err, context.Canceled) {
		return 0, nil
	}
	if err != nil {
		return 1, err
	}
	args := make([]string, 0, len(selected.Ports)+2)
	for _, port := range selected.Ports {
		args = append(args, formatCLIEndpoint(selected.Source, strconv.FormatUint(uint64(port), 10)))
	}
	dest := ""
	if len(args) == 1 {
		dest, err = portPrompt("Listen on "+cleanText(selected.Target)+" at port: ", strconv.FormatUint(uint64(selected.Ports[0]), 10))
		if err != nil {
			return 1, err
		}
	}
	args = append(args, formatCLIEndpoint(selected.Target, dest))
	if selected.Protocol == "udp" {
		args = append(args, "--udp")
	}
	return browseCommand("forward", a.ssh, args...)
}

func portPrompt(prompt, initial string) (string, error) {
	var port int
	err := termui.RunLocalConsole(func(*termui.LocalConsole) error {
		input, err := newLocalInput()
		if err != nil {
			return err
		}
		port, err = readPortInput(input, prompt, initial)
		return errors.Join(err, input.Close())
	})
	return strconv.Itoa(port), err
}
