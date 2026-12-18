package main

import (
	"context"
	"fmt"
	"io"
	"net/netip"
	"os"
)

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
