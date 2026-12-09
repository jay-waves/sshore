package main

import (
	"context"
	"fmt"
	"os"
	"runtime"

	"github.com/jay-waves/sshore/internal/wsl"
)

func runTunnel(parsed cliArguments) (int, error) {
	if protocol, ok := parseReverseProtocol(parsed.operand(0)); ok {
		if len(parsed.ssh) != 0 {
			return 2, usage("tunnel :: does not accept SSH options")
		}
		return requestReverseTunnel(protocol, parsed.value("--name", ""))
	}
	host, protocol := splitHostProtocol(parsed.operand(0))
	debugf("tunnel request: target=%s protocol=%s family=%s", host, protocol, map[bool]string{true: "IPv4", false: "default"}[parsed.has("-4")])
	if parsed.has("-6") {
		debugf("tunnel request forces IPv6 SSH")
	}
	if runtime.GOOS == "windows" {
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
	if err := validateTunnelHost(host); err != nil {
		return 2, err
	}
	return startTun(tunConfig{Host: host, Protocol: protocol, SSH: parsed.ssh, Name: parsed.value("--name", "")})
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

func requestReverseTunnel(protocol, name string) (int, error) {
	if !currentShell().Hosted {
		return 2, usage("tunnel :: is available from an attached remote shell")
	}
	backend, ok := tunnelBackend.(reverseTunnelPlatform)
	if !ok {
		return 1, errReverseTunUnsupported
	}
	return backend.startReverse(protocol, name)
}
