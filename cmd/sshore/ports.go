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
	var selected ports.Listener
	err = termui.RunLocalConsole(func(console *termui.LocalConsole) error {
		var err error
		selected, err = console.PickPort(loc.host, peer.host != "", func(ctx context.Context) (ports.ListenerSnapshot, error) {
			return browseListeners(ctx, loc.host, a.ssh)
		})
		return err
	})
	if errors.Is(err, context.Canceled) {
		return 0, nil
	}
	if err != nil {
		return 1, err
	}
	port := strconv.FormatUint(uint64(selected.Port), 10)
	dest, err := portPrompt("Listen on "+cleanText(peer.host)+" at port: ", port)
	if err != nil {
		return 1, err
	}
	if _, err = parsePort(dest); err != nil {
		return 2, err
	}
	args := []string{formatCLIEndpoint(loc.host, port), formatCLIEndpoint(peer.host, dest)}
	if selected.Protocol == "udp" {
		args = append(args, "--udp")
	}
	return browseCommand("forward", a.ssh, args...)
}

func portPrompt(prompt, initial string) (string, error) {
	var value string
	err := termui.RunLocalConsole(func(*termui.LocalConsole) error {
		input, err := newLocalInput()
		if err != nil {
			return err
		}
		value, err = input.ReadPrefilled(prompt, false, initial)
		return errors.Join(err, input.Close())
	})
	return value, err
}

type browseLocation struct{ host, dir string }

func parsePortLocations(a cliArguments) (source, peer browseLocation, err error) {
	source.host = "here"
	switch len(a.operands) {
	case 1:
		source.host = a.operand(0)
		if err := validateHostOperand(a.command, source.host); err != nil {
			return source, peer, usage("use %s [HOST] or specify both endpoints", a.command)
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
