package main

import (
	"context"
	"fmt"
	"os"
	"strings"
)

func validateImportHost(host string) error {
	host, _, err := parseImportProtocol(host)
	if err != nil {
		return err
	}
	if host == "." || host == ".." {
		return usage("tunnel requires an SSH host")
	}
	return validateHostOperand("tunnel", host)
}

func parseImportProtocol(ref string) (string, string, error) {
	index := strings.LastIndexByte(ref, ':')
	if index < 0 {
		return ref, "tcp", nil
	}
	host, protocol := ref[:index], ref[index+1:]
	if protocol != "tcp" && protocol != "udp" {
		return ref, "tcp", nil
	}
	return host, protocol, nil
}

func runHostMount(parsed cliArguments) (int, error) {
	endpoint := parsed.operand(0)
	if endpoint == "::" {
		return runRemoteMountApproval(parsed)
	}
	host, remote := "", ""
	var err error
	if !strings.ContainsAny(endpoint, ":/\\") {
		host, remote = endpoint, "/"
	} else {
		host, remote, err = splitMountEndpoint(endpoint)
	}
	if err != nil {
		return 2, err
	}
	if remote == "" {
		remote = "/"
	}
	if err := validateHostOperand("mount", host); err != nil {
		return 2, err
	}
	o := ftpOptions{Host: host, Remote: remote, Name: parsed.value("--name", ""), SSH: parsed.ssh,
		IOTimeoutNanos: defaultMountIOTimeout.Nanoseconds(), ExposeMountPaths: remote == "/" || remote == "~"}
	if err := validateMountConfig(o); err != nil {
		return 2, err
	}
	record, err := launchMount(context.Background(), o)
	if err != nil {
		return 1, fmt.Errorf("mount %s: %w", host, err)
	}
	reportResourceStartup(record)
	fmt.Fprintln(os.Stdout, record.Mountpoint)
	return 0, nil
}

func runTunnel(parsed cliArguments) (int, error) {
	if protocol, ok := parseReverseProtocol(parsed.operand(0)); ok {
		if len(parsed.ssh) != 0 {
			return 2, usage("tunnel :: does not accept SSH options")
		}
		return runRemoteNetworkApproval(protocol, parsed.value("--name", ""))
	}
	return startTunnel(parsed.operand(0), parsed.ssh, parsed.value("--name", ""))
}

func parseReverseProtocol(ref string) (string, bool) {
	switch ref {
	case "::", "::tcp":
		return "tcp", true
	case "::udp":
		return "udp", true
	default:
		return "", false
	}
}
