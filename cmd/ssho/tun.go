package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/workerargs"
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

type captureWorkerArgs struct {
	WSL         string `arg:"--wsl"`
	NoReconnect bool   `arg:"--no-reconnect"`
}

type tunnelWorkerArgs struct {
	TargetHost string `arg:"--target-host,required"`
	Protocol   string `arg:"--protocol,required"`
	Resource   string `arg:"--resource,required"`
}

func (tunnel tunConfig) workerArgs(key string) tunnelWorkerArgs {
	return tunnelWorkerArgs{TargetHost: tunnel.Target.String(), Protocol: tunnel.Protocol, Resource: key}
}

func runNativeTunnelConfig(ctx context.Context, tunnel tunConfig) (int, error) {
	if err := tunnel.validate(); err != nil {
		return 2, err
	}
	launch := workerLaunch{log: os.Stderr, prompt: promptSSHSecret}
	dest := sshio.Destination{Host: tunnel.Host, Port: "wsl"}
	if !tunnel.WSL {
		var err error
		dest, err = sshio.ResolveDirectDestination(ctx, sshio.Options{Host: tunnel.Host, Args: tunnel.SSH})
		if err != nil {
			return 2, err
		}
	}
	virtualIP, worker, err := startTunnelWorker(ctx, launch, tunnel, dest)
	if err != nil {
		return 1, err
	}
	fmt.Fprintln(os.Stdout, virtualIP)
	if err := worker.wait(); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			if exit.ExitCode() >= 0 && exit.ExitCode() <= 255 {
				return exit.ExitCode(), nil
			}
		}
		return 1, err
	}
	return 0, nil
}

func startReverseTunnel(ctx context.Context, launch workerLaunch, tunnel tunConfig) (netip.Addr, *runningWorker, error) {
	if err := tunnel.validate(); err != nil {
		return netip.Addr{}, nil, err
	}
	destination, err := sshio.ResolveDirectDestination(ctx, sshio.Options{Host: tunnel.Host, Args: tunnel.SSH, Directory: launch.directory})
	if err != nil {
		return netip.Addr{}, nil, err
	}
	return startTunnelWorker(ctx, launch, tunnel, destination)
}

func startTunnelWorker(parent context.Context, launch workerLaunch, tunnel tunConfig, dest sshio.Destination) (netip.Addr, *runningWorker, error) {
	name := "ssho-capture"
	options := tunnel.workerArgs(nativeTunnelResource(dest, tunnel))
	var auth sshio.NativeWorkerHandoff
	var err error
	switch {
	case tunnel.WSL:
		auth.Args, err = workerargs.Encode(captureWorkerArgs{WSL: tunnel.Host}, options)
	case tunnel.Reverse:
		name = "ssho-forward"
		auth, err = sshio.PrepareNativeWorkerHandoff(parent, dest, launch.prompt, options)
	default:
		auth, err = sshio.PrepareNativeWorkerHandoff(parent, dest, launch.prompt, captureWorkerArgs{NoReconnect: tunnel.NoReconnect}, options)
	}
	if err != nil {
		return netip.Addr{}, nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	timer := time.AfterFunc(time.Minute, cancel)
	var credentials io.Reader
	if !tunnel.WSL {
		credentials = auth.Stdin()
	}
	cmd, _, stdout, err := launch.start(ctx, name, auth.Args, credentials, false)
	auth.Clear()
	if err != nil {
		timer.Stop()
		cancel()
		return netip.Addr{}, nil, err
	}
	reader := bufio.NewReader(stdout)
	ip, err := readTunnelReady(reader)
	if !timer.Stop() {
		err = context.DeadlineExceeded
	}
	if parent.Err() != nil {
		err = parent.Err()
	}
	if err != nil {
		cancel()
		cmd.Wait()
		return netip.Addr{}, nil, fmt.Errorf("%s failed before readiness: %w", name, err)
	}
	return ip, watchWorker(cmd, reader, cancel, func() error { cancel(); return nil }), nil
}

func readTunnelReady(reader *bufio.Reader) (netip.Addr, error) {
	line, err := reader.ReadSlice('\n')
	if err != nil {
		return netip.Addr{}, err
	}
	raw, ok := bytes.CutPrefix(line, []byte("READY "))
	ip, err := netip.ParseAddr(string(bytes.TrimRight(raw, "\r\n")))
	if err != nil || !ok || !tunnelPool.Contains(ip) || ip == tunnelPool.Addr() || ip == netip.AddrFrom4([4]byte{127, 9, 255, 255}) {
		return netip.Addr{}, errors.New("invalid tunnel readiness address")
	}
	return ip, nil
}

func nativeTunnelResource(destination sshio.Destination, tunnel tunConfig) string {
	// Protocol is a lease on this resource, not part of its identity.
	seed := fmt.Sprintf("%q/%q/%q/%q/%s/%t/%t", tunnel.Host, destination.User,
		destination.Host, destination.Port, tunnel.Target, tunnel.Reverse, tunnel.WSL)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(seed)))
}
