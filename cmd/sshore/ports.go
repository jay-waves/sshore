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
	stream, err := startHostService(ctx, host, ssh, "listeners")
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
	loc, peer, err := parsePortLocations(a)
	if err != nil {
		return 2, err
	}
	if !termui.HasLocalTerminal() {
		return 1, errors.New("lp requires an interactive terminal; use sshore forward in scripts")
	}
	if peer.host == "origin" {
		return 0, requestOperations([]operation{{Kind: "lp"}})
	}
	var selected termui.PortSelection
	err = termui.RunLocalConsole(func(console *termui.LocalConsole) error {
		var err error
		selected, err = console.PickPorts(loc.host, peer.host, maxRequestItems, func(ctx context.Context, host string) (ports.ListenerSnapshot, error) {
			return browseListeners(ctx, host, a.ssh)
		})
		return err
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

type browseLocation struct{ host, dir string }

func parsePortLocations(a cliArguments) (source, peer browseLocation, err error) {
	source.host = "here"
	switch len(a.operands) {
	case 0:
		if os.Getenv("SSHORE_SOCKET") != "" {
			peer.host = "origin"
		}
	case 1:
		source.host = a.operand(0)
		if err := validateHostOperand(a.command, source.host); err != nil {
			return source, peer, usage("use %s [HOST] or specify both endpoints", a.command)
		}
		if source.host != "here" && os.Getenv("SSHORE_SOCKET") == "" {
			peer.host = "here"
		}
	case 2:
		source.host, source.dir, err = splitEndpoint(a.operand(0))
		if err != nil {
			return source, peer, err
		}
		peer.host, peer.dir, err = splitEndpoint(a.operand(1))
		if err != nil {
			return source, peer, err
		}
		if (source.host == "here") == (peer.host == "here") {
			return source, peer, usage("%s requires one local endpoint and one peer", a.command)
		}
		if source.dir != "" || peer.dir != "" {
			return source, peer, usage("lp endpoints take no value after the colon")
		}
		attached := os.Getenv("SSHORE_SOCKET") != ""
		if attached != (peer.host == "origin") {
			return source, peer, usage("%s pairs use : and :: inside an attached shell, or : and an SSH host outside it", a.command)
		}
	}
	if source.host == "origin" {
		return source, peer, usage("browse here or an SSH host")
	}
	if source.host == "here" && (peer.host == "" || peer.host == "origin") && len(a.ssh) > 0 {
		return source, peer, usage("this browser has no SSH host for the SSH options")
	}
	return source, peer, nil
}
