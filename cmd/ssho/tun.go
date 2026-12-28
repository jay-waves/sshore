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
	"path/filepath"
	"runtime"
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

func runReverseTun(ctx context.Context, config resourceConfig, log io.Writer, handoff resourceHandoff,
	prompt func(context.Context, string) ([]byte, error)) error {

	tunnel := *config.Tunnel
	if !tunnel.Reverse {
		return fmt.Errorf("expected a reverse tunnel")
	}
	if err := tunnel.validate(); err != nil {
		return err
	}
	ip, stop, done, err := startNativeReverseTunnel(ctx, tunnel, config.Directory, config.Env, prompt, log)
	if err != nil {
		return err
	}
	defer stop()
	record := config.resource()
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

type captureWorkerArgs struct {
	WSL         string `arg:"--wsl"`
	NoReconnect bool   `arg:"--no-reconnect"`
	LocalPort   string `arg:"--local-port,required"`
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
	if tunnel.WSL {
		key := nativeTunnelResource(sshio.Destination{Host: tunnel.Host, Port: "wsl"}, tunnel)
		args, err := workerargs.Encode(captureWorkerArgs{WSL: tunnel.Host, LocalPort: "0"}, tunnel.workerArgs(key))
		if err != nil {
			return 1, err
		}
		return launchNativeTunnel(ctx, args, nil)
	}
	destination, err := sshio.ResolveDirectDestination(ctx, sshio.Options{
		Host: tunnel.Host,
		Args: tunnel.SSH,
	})
	if err != nil {
		return 2, err
	}
	key := nativeTunnelResource(destination, tunnel)
	handoff, err := sshio.PrepareNativeWorkerHandoff(ctx, destination, promptSSHSecret)
	if err != nil {
		return 1, err
	}
	defer handoff.Clear()
	args, err := workerargs.Append(handoff.Args, captureWorkerArgs{NoReconnect: tunnel.NoReconnect, LocalPort: "0"}, tunnel.workerArgs(key))
	if err != nil {
		return 1, err
	}
	input := append(handoff.Secret, '\n')
	if cap(handoff.Secret) < len(input) {
		handoff.Clear()
	}
	return launchNativeTunnel(ctx, args, input)
}

func launchNativeTunnel(ctx context.Context, args []string, input []byte) (int, error) {
	defer clear(input)
	worker, err := nativeWorkerPath("ssho-capture")
	if err != nil {
		return 1, err
	}

	workerCtx, stop := context.WithCancel(ctx)
	defer stop()
	cmd := exec.CommandContext(workerCtx, worker, args...)
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	cmd.Stderr = os.Stderr
	virtualIP, done, err := startTunnelWorker(workerCtx, stop, cmd)
	if err != nil {
		return 1, err
	}
	clear(input)
	fmt.Fprintln(os.Stdout, virtualIP)
	if err := <-done; err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			if exit.ExitCode() >= 0 && exit.ExitCode() <= 255 {
				return exit.ExitCode(), nil
			}
		}
		return 1, err
	}
	return 0, nil
}

func startNativeReverseTunnel(ctx context.Context, tunnel tunConfig, directory string, env []string,
	prompt func(context.Context, string) ([]byte, error), log io.Writer) (netip.Addr, func(), <-chan error, error) {
	destination, err := sshio.ResolveDirectDestination(ctx, sshio.Options{
		Host: tunnel.Host, Args: tunnel.SSH, Directory: directory,
	})
	if err != nil {
		return netip.Addr{}, nil, nil, err
	}
	key := nativeTunnelResource(destination, tunnel)
	handoff, err := sshio.PrepareNativeWorkerHandoff(ctx, destination, prompt)
	if err != nil {
		return netip.Addr{}, nil, nil, err
	}
	defer handoff.Clear()
	if bytes.ContainsAny(handoff.Secret, "\r\n") {
		return netip.Addr{}, nil, nil, fmt.Errorf("invalid multiline SSH secret")
	}
	args, err := workerargs.Append(handoff.Args, tunnel.workerArgs(key))
	if err != nil {
		return netip.Addr{}, nil, nil, err
	}
	worker, err := nativeWorkerPath("ssho-forward")
	if err != nil {
		return netip.Addr{}, nil, nil, err
	}
	workerCtx, stop := context.WithCancel(ctx)
	cmd := exec.CommandContext(workerCtx, worker, args...)
	cmd.Dir, cmd.Env, cmd.Stderr = directory, env, log
	input := append(handoff.Secret, '\n')
	if cap(handoff.Secret) < len(input) {
		handoff.Clear()
	}
	defer clear(input)
	cmd.Stdin = bytes.NewReader(input)
	virtualIP, done, err := startTunnelWorker(workerCtx, stop, cmd)
	if err != nil {
		stop()
		return netip.Addr{}, nil, nil, err
	}
	return virtualIP, stop, done, nil
}

func startTunnelWorker(ctx context.Context, stop context.CancelFunc, cmd *exec.Cmd) (netip.Addr, <-chan error, error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return netip.Addr{}, nil, err
	}
	if err := cmd.Start(); err != nil {
		return netip.Addr{}, nil, fmt.Errorf("start %s: %w", cmd.Args[0], err)
	}
	done := make(chan error, 1)
	type startup struct {
		ip  netip.Addr
		err error
	}
	ready := make(chan startup, 1)
	go func() {
		reader := bufio.NewReader(stdout)
		line, err := reader.ReadSlice('\n')
		var ip netip.Addr
		if err == nil {
			raw, ok := bytes.CutPrefix(line, []byte("READY "))
			ip, err = netip.ParseAddr(string(bytes.TrimRight(raw, "\r\n")))
			if !ok || !tunnelPool.Contains(ip) || ip == tunnelPool.Addr() || ip == netip.AddrFrom4([4]byte{127, 9, 255, 255}) {
				err = errors.New("invalid tunnel readiness address")
			}
		}
		ready <- startup{ip, err}
		if err == nil {
			_, _ = io.Copy(io.Discard, reader)
		}
		done <- cmd.Wait()
	}()
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	select {
	case result := <-ready:
		err = result.err
		if err == nil && ctx.Err() == nil {
			return result.ip, done, nil
		}
	case <-timer.C:
		err = context.DeadlineExceeded
	case <-ctx.Done():
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	stop()
	<-done
	return netip.Addr{}, nil, fmt.Errorf("%s failed before readiness: %w", cmd.Args[0], err)
}

func nativeWorkerPath(name string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	worker := filepath.Join(filepath.Dir(exe), name)
	if runtime.GOOS == "windows" {
		worker += ".exe"
	} else if filepath.Dir(exe) == "/usr/bin" {
		worker = filepath.Join("/usr/lib/ssho", name)
	}
	return worker, nil
}

func nativeTunnelResource(destination sshio.Destination, tunnel tunConfig) string {
	// Protocol is a lease on this resource, not part of its identity.
	seed := fmt.Sprintf("%q/%q/%q/%q/%s/%t/%t", tunnel.Host, destination.User,
		destination.Host, destination.Port, tunnel.Target, tunnel.Reverse, tunnel.WSL)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(seed)))
}
