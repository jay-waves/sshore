package main

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/jay-waves/sshore/internal/wsl"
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
	if runtime.GOOS == "windows" {
		registered, _ := wsl.IsRegistered(host)
		if registered {
			if len(parsed.ssh) != 0 || parsed.has("--name") || parsed.has("--read-only") {
				return 2, usage("WSL UNC paths do not support SSH, --name or --read-only mount options")
			}
			unc, err := wsl.UNCPath(context.Background(), host, remote)
			if err != nil {
				return 1, fmt.Errorf("resolve WSL mount path: %w", err)
			}
			info, err := os.Stat(unc)
			if err != nil {
				return 1, fmt.Errorf("access WSL path %q: %w", unc, err)
			}
			if !info.IsDir() {
				return 1, fmt.Errorf("WSL mount path %q is not a directory", unc)
			}
			fmt.Fprintln(os.Stdout, unc)
			return 0, nil
		}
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
	if runtime.GOOS == "windows" {
		host, _, _ := parseImportProtocol(parsed.operand(0))
		if distro, _ := wsl.IsRegistered(host); distro {
			if len(parsed.ssh) != 0 || parsed.has("--name") {
				return 2, usage("WSL tunnel destinations do not accept SSH options or --name")
			}
			address, err := wsl.IPv4Address(context.Background(), host)
			if err != nil {
				return 1, fmt.Errorf("WSL address unavailable: %w\n\nssho tun requires a WSL 2 distribution using NAT networking with an assigned IPv4 address. In %%USERPROFILE%%\\.wslconfig, set:\n\n[wsl2]\nnetworkingMode=nat\n\nThen run `wsl --shutdown`, start %s again, and verify inside it with `ip -4 -o addr show scope global`. Run `ssho tun %s` again to print its address.", err, host, host)
			}
			fmt.Fprintln(os.Stdout, address)
			return 0, nil
		}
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
