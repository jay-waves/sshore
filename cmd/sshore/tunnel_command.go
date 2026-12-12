package main

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"runtime"
	"strings"

	"github.com/jay-waves/sshore/internal/tun"
	"github.com/jay-waves/sshore/internal/wsl"
)

func splitTunnelSource(value string) (string, netip.Addr, string, error) {
	source, protocol := value, "tcp"
	if i := strings.LastIndexByte(value, ':'); i >= 0 && tun.ParseProtocol(value[i+1:]) != 0 {
		source, protocol = value[:i], value[i+1:]
	}
	if isBareSSHHost(source) {
		return source, netip.MustParseAddr("127.0.0.1"), protocol, nil
	}
	i := strings.LastIndexByte(source, ':')
	addr, err := netip.ParseAddr(source[i+1:])
	if err != nil || !tun.ValidTarget(addr) {
		return "", netip.Addr{}, "", usage("expected SOURCE[:IPv4][:tcp|udp|dns|quic] with a unicast IPv4 outside 127.9.0.0/16")
	}
	return source[:i], addr, protocol, nil
}

func runTunnel(parsed cliArguments) (int, error) {
	source, ip, protocol, err := splitTunnelSource(parsed.operand(0))
	if err != nil {
		return 2, err
	}
	target := parsed.operand(1)
	reverse := source == "local"
	host := source
	if reverse {
		if target == "" || target == "local" {
			return 2, usage("a local tunnel source requires an explicit remote host")
		}
		host = target
	} else if len(parsed.operands) > 1 && target != "local" {
		return 2, usage("a remote tunnel source requires a local target")
	}
	debugf("tunnel request: host=%s reverse=%t protocol=%s family=%s", host, reverse, protocol, map[bool]string{true: "IPv4", false: "default"}[parsed.has("-4")])
	if parsed.has("-6") {
		debugf("tunnel request forces IPv6 SSH")
	}
	if runtime.GOOS == "windows" {
		if distro, _ := wsl.IsRegistered(host); distro {
			if reverse {
				return 2, usage("a WSL distribution cannot be a reverse tunnel target")
			}
			if source != strings.TrimSuffix(parsed.operand(0), ":"+protocol) || len(parsed.ssh) != 0 || parsed.has("--name") {
				return 2, usage("WSL tunnel destinations do not accept a target IP, SSH options or --name")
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
	if commandDebug {
		parsed.ssh = append([]string{"-v"}, parsed.ssh...)
	}
	return startTun(tunConfig{Host: host, Target: ip, Protocol: protocol, SSH: parsed.ssh, Name: parsed.value("--name", ""), Reverse: reverse})
}
