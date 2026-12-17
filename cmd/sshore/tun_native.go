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
	"strconv"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/tun"
)

// Internal invocation: HOST LOCAL_PORT TARGET_IP:PORT VIRTUAL_IP PIN IDENTITY_OR_DASH [SSH_OPTIONS...]
// The caller supplies the trusted host key pin and a pipe with one secret line.
func runNativeTunnel(ctx context.Context, args []string) (int, error) {
	if len(args) < 6 {
		return 2, fmt.Errorf("expected host, local port, target, virtual IP, SHA256 pin and identity or -")
	}
	target, err := netip.ParseAddrPort(args[2])
	if err != nil || !tun.ValidTarget(target.Addr()) || target.Port() == 0 {
		return 2, fmt.Errorf("expected a unicast IPv4 tunnel target and TCP port")
	}
	virtualIP, err := netip.ParseAddr(args[3])
	if err != nil || !netip.MustParsePrefix("127.9.0.0/16").Contains(virtualIP) {
		return 2, fmt.Errorf("expected a virtual IPv4 address in 127.9.0.0/16")
	}
	dest, err := sshio.ResolveDirectDestination(ctx, sshio.Options{Host: args[0], Args: args[6:]})
	if err != nil {
		return 2, err
	}
	workerArgs := []string{
		"--mode", "client", "--ssh-host", dest.Host, "--ssh-port", dest.Port,
		"--user", dest.User, "--host-key-sha256", args[4], "--secret-stdin",
		"--local-port", args[1], "--target-host", target.Addr().String(),
		"--target-port", fmt.Sprint(target.Port()), "--divert-ip", virtualIP.String(),
	}
	if args[5] == "-" {
		workerArgs = append(workerArgs, "--auth", "password")
	} else {
		key, err := filepath.Abs(args[5])
		if err != nil {
			return 2, err
		}
		workerArgs = append(workerArgs, "--auth", "publickey", "--identity-file", key)
	}
	exe, err := os.Executable()
	if err != nil {
		return 1, err
	}
	name := "ssho-tunnel"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	cmd := exec.CommandContext(ctx, filepath.Join(filepath.Dir(exe), name), workerArgs...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			if exit.ExitCode() < 0 || exit.ExitCode() > 255 {
				return 1, err
			}
			return exit.ExitCode(), nil
		}
		return 1, err
	}
	return 0, nil
}

func runNativeTunnelConfig(ctx context.Context, tunnel tunConfig) (int, error) {
	if err := tunnel.validate(); err != nil {
		return 2, err
	}
	if tunnel.WSL {
		ip := nativeTunnelAddress(sshio.Destination{Host: tunnel.Host, Port: "wsl"}, tunnel)
		return launchNativeTunnel(ctx, ip, []string{
			"--mode", "client", "--wsl", tunnel.Host, "--local-port", "0",
			"--target-host", tunnel.Target.String(), "--protocol", tunnel.Protocol,
			"--divert-ip", ip.String(),
		}, nil)
	}
	destination, err := sshio.ResolveDirectDestination(ctx, sshio.Options{
		Host: tunnel.Host,
		Args: tunnel.SSH,
	})
	if err != nil {
		return 2, err
	}
	virtualIP := nativeTunnelAddress(destination, tunnel)
	identities := make([]string, 0, len(destination.IdentityFiles))
	for _, path := range destination.IdentityFiles {
		info, statErr := os.Stat(path)
		if statErr == nil && info.Mode().IsRegular() {
			identities = append(identities, path)
		}
	}
	auth := "password"
	var secret []byte
	if len(identities) != 0 {
		auth = "publickey"
		secret, err = promptSSHSecret(ctx, identities[0])
	} else {
		secret, err = promptSSHSecret(ctx, "\x00password:"+destination.User+"@"+destination.Host)
	}
	if err != nil {
		return 1, err
	}
	defer clear(secret)

	args := []string{
		"--mode", "client", "--ssh-host", destination.Host,
		"--ssh-port", destination.Port, "--user", destination.User,
		"--local-port", "0", "--target-host", tunnel.Target.String(),
		"--protocol", tunnel.Protocol, "--auth", auth, "--secret-stdin",
	}
	if destination.HostKeyAlias != "" && destination.HostKeyAlias != "none" {
		args = append(args, "--host-key-alias", destination.HostKeyAlias)
	}
	for _, path := range destination.KnownHosts {
		args = append(args, "--known-hosts", path)
	}
	if auth == "publickey" {
		for _, path := range identities {
			args = append(args, "--identity-file", path)
		}
	}
	if runtime.GOOS == "windows" {
		args = append(args, "--divert-ip", virtualIP.String())
	} else {
		cgroup, err := nativeTunnelCgroupPath()
		if err != nil {
			return 1, err
		}
		args = append(args, "--virtual-ip", virtualIP.String(), "--cgroup-path", cgroup)
	}

	return launchNativeTunnel(ctx, virtualIP, args, append(secret, '\n'))
}

func launchNativeTunnel(ctx context.Context, virtualIP netip.Addr, args []string, input []byte) (int, error) {
	defer clear(input)
	worker, err := os.Executable()
	if err != nil {
		return 1, err
	}
	worker = filepath.Join(filepath.Dir(worker), "ssho-tunnel")
	if runtime.GOOS == "windows" {
		worker += ".exe"
	} else if worker == "/usr/bin/ssho-tunnel" {
		worker = "/usr/lib/ssho/ssho-tunnel"
	}

	cmd := exec.CommandContext(ctx, worker, args...)
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 1, err
	}
	if err := cmd.Start(); err != nil {
		return 1, err
	}
	ready, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || ready != "READY\n" {
		waitErr := cmd.Wait()
		if err != nil {
			return 1, fmt.Errorf("start native tunnel: %w", err)
		}
		return 1, fmt.Errorf("native tunnel did not become ready: %s (%v)", ready, waitErr)
	}
	fmt.Fprintln(os.Stdout, virtualIP)
	_, _ = io.Copy(io.Discard, stdout)
	if err := cmd.Wait(); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			if exit.ExitCode() >= 0 && exit.ExitCode() <= 255 {
				return exit.ExitCode(), nil
			}
		}
		return 1, err
	}
	return 0, nil
}

func nativeTunnelAddress(destination sshio.Destination, tunnel tunConfig) netip.Addr {
	seed := fmt.Sprintf("%s@%s:%s/%s/%s", destination.User,
		destination.Host, destination.Port, tunnel.Target, tunnel.Protocol)
	hash := sha256.Sum256([]byte(seed))
	value := uint16(hash[0])<<8 | uint16(hash[1])
	if value == 0 {
		value = 1
	} else if value == ^uint16(0) {
		value--
	}
	return netip.AddrFrom4([4]byte{127, 9, byte(value >> 8), byte(value)})
}

func nativeTunnelCgroupPath() (string, error) {
	uid := os.Getenv("SUDO_UID")
	if uid == "" {
		uid = strconv.Itoa(os.Getuid())
	}
	if _, err := strconv.ParseUint(uid, 10, 32); err != nil {
		return "", fmt.Errorf("invalid SUDO_UID %q", uid)
	}
	path := filepath.Join("/sys/fs/cgroup/user.slice", "user-"+uid+".slice")
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("cannot find the cgroup v2 user scope %s", path)
	}
	return path, nil
}
