package main

import (
	"context"
	"fmt"
	"io"
	"net/netip"
	"os"
	"strings"
)

func splitTunnelSource(value string) (string, netip.Addr, string, error) {
	source, protocol := value, "tcp"
	if i := strings.LastIndexByte(value, ':'); i >= 0 && validTunnelProtocol(value[i+1:]) {
		source, protocol = value[:i], value[i+1:]
	}
	if isBareSSHHost(source) {
		return source, netip.MustParseAddr("127.0.0.1"), protocol, nil
	}
	i := strings.LastIndexByte(source, ':')
	addr, err := netip.ParseAddr(source[i+1:])
	if err != nil || !validTunnelTarget(addr) {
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
	distro := registeredWSL(host)
	if (distro || reverse) && parsed.has("--no-reconnect") {
		return 2, usage("--no-reconnect requires a direct SSH tunnel")
	}
	if distro {
		if reverse {
			return 2, usage("a WSL distribution cannot be a reverse tunnel target")
		}
		if len(parsed.ssh) != 0 {
			return 2, usage("WSL distributions do not accept SSH options")
		}
	}
	if err := validateTunnelHost(host); err != nil {
		return 2, err
	}
	if commandDebug && !distro {
		parsed.ssh = append([]string{"-v"}, parsed.ssh...)
	}
	return startTun(tunConfig{Host: host, NoReconnect: parsed.has("--no-reconnect"), WSL: distro, Target: ip, Protocol: protocol, SSH: parsed.ssh, Reverse: reverse})
}

func validTunnelProtocol(protocol string) bool {
	switch protocol {
	case "tcp", "udp", "quic", "dns":
		return true
	}
	return false
}

var tunnelPool = netip.MustParsePrefix("127.9.0.0/16")

func validTunnelTarget(ip netip.Addr) bool {
	return ip.Is4() && (ip.IsGlobalUnicast() || ip.IsLoopback()) &&
		!tunnelPool.Contains(ip)
}

type tunConfig struct {
	Host        string
	Target      netip.Addr
	Protocol    string
	SSH         []string
	Reverse     bool
	NoReconnect bool
	WSL         bool `json:"WSL,omitzero"`
}

func startTun(tunnel tunConfig) (int, error) {
	if tunnel.Reverse {
		if err := tunnel.validate(); err != nil {
			return 2, err
		}
		record, err := launchResourceBackground(context.Background(), resourceConfig{Tunnel: &tunnel}, "")
		if err != nil {
			return 1, fmt.Errorf("reverse tunnel %s: %w", tunnel.Host, err)
		}
		reportResourceStartup(record)
		fmt.Fprintln(os.Stdout, record.HostIP)
		return 0, nil
	}
	return runNativeTunnelConfig(context.Background(), tunnel)
}

func validateTunnelHost(host string) error {
	if host == "." || host == ".." {
		return usage("tunnel requires an SSH host")
	}
	return validateHostOperand("tunnel", host)
}

func (n tunConfig) validate() error {
	if n.WSL && (n.Reverse || len(n.SSH) != 0) {
		return fmt.Errorf("WSL tunnels require a forward connection without SSH options")
	}
	if !validTunnelTarget(n.Target) {
		return fmt.Errorf("invalid tunnel target %s", n.Target)
	}
	if !validTunnelProtocol(n.Protocol) {
		return fmt.Errorf("tunnel protocol must be tcp, udp, dns or quic")
	}
	return validateTunnelHost(n.Host)
}

func runReverseTun(ctx context.Context, request localDaemonRequest, log io.Writer, handoff mountHandoff) error {
	config := request.Resource
	tunnel := *config.Tunnel
	if !tunnel.Reverse {
		return fmt.Errorf("expected a reverse tunnel")
	}
	if err := tunnel.validate(); err != nil {
		return err
	}
	_, prompt := config.Auth.callbacks()
	if prompt == nil {
		prompt = promptSSHSecret
	}
	ip, stop, done, err := startNativeReverseTunnel(ctx, tunnel, request.Directory, request.Env, prompt, log)
	if err != nil {
		return err
	}
	defer stop()
	record := config.record()
	record.HostIP = ip.String()
	if err := handoff(record, nil, func() error {
		stop()
		return nil
	}); err != nil {
		stop()
		<-done
		return err
	}
	return <-done
}
