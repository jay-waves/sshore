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
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
)

func runNativeTunnelConfig(ctx context.Context, tunnel tunConfig) (int, error) {
	if err := tunnel.validate(); err != nil {
		return 2, err
	}
	if tunnel.WSL {
		ip := nativeTunnelAddress(sshio.Destination{Host: tunnel.Host, Port: "wsl"}, tunnel)
		return launchNativeTunnel(ctx, ip, []string{
			"--wsl", tunnel.Host, "--local-port", "0",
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
	args, secret, err := nativeSSHArgs(ctx, destination, promptSSHSecret)
	if err != nil {
		return 1, err
	}
	defer clear(secret)
	if tunnel.NoReconnect {
		args = append(args, "--no-reconnect")
	}
	args = append(args, "--local-port", "0", "--target-host", tunnel.Target.String(), "--protocol", tunnel.Protocol)
	if runtime.GOOS == "windows" {
		args = append(args, "--divert-ip", virtualIP.String())
	} else {
		cgroup, err := nativeTunnelCgroupPath()
		if err != nil {
			return 1, err
		}
		args = append(args, "--virtual-ip", virtualIP.String(), "--cgroup-path", cgroup)
	}

	input := append(secret, '\n')
	if cap(secret) < len(input) {
		clear(secret)
	}
	return launchNativeTunnel(ctx, virtualIP, args, input)
}

func launchNativeTunnel(ctx context.Context, virtualIP netip.Addr, args []string, input []byte) (int, error) {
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
	done, err := startTunnelWorker(workerCtx, stop, cmd)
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
	virtualIP := nativeTunnelAddress(destination, tunnel)
	args, secret, err := nativeSSHArgs(ctx, destination, prompt)
	if err != nil {
		return netip.Addr{}, nil, nil, err
	}
	defer clear(secret)
	if bytes.ContainsAny(secret, "\r\n") {
		return netip.Addr{}, nil, nil, fmt.Errorf("invalid multiline SSH secret")
	}
	args = append(args, "--virtual-ip", virtualIP.String(),
		"--target-host", tunnel.Target.String(), "--protocol", tunnel.Protocol)
	worker, err := nativeWorkerPath("ssho-forward")
	if err != nil {
		return netip.Addr{}, nil, nil, err
	}
	workerCtx, stop := context.WithCancel(ctx)
	cmd := exec.CommandContext(workerCtx, worker, args...)
	cmd.Dir, cmd.Env, cmd.Stderr = directory, env, log
	input := append(secret, '\n')
	if cap(secret) < len(input) {
		clear(secret)
	}
	defer clear(input)
	cmd.Stdin = bytes.NewReader(input)
	done, err := startTunnelWorker(workerCtx, stop, cmd)
	if err != nil {
		stop()
		return netip.Addr{}, nil, nil, err
	}
	return virtualIP, stop, done, nil
}

func startTunnelWorker(ctx context.Context, stop context.CancelFunc, cmd *exec.Cmd) (<-chan error, error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", cmd.Args[0], err)
	}
	done := make(chan error, 1)
	ready := make(chan error, 1)
	go func() {
		reader := bufio.NewReader(stdout)
		line, err := reader.ReadSlice('\n')
		if err == nil && !bytes.Equal(line, []byte("READY\n")) && !bytes.Equal(line, []byte("READY\r\n")) {
			err = errors.New("invalid readiness line")
		}
		ready <- err
		if err == nil {
			_, _ = io.Copy(io.Discard, reader)
		}
		done <- cmd.Wait()
	}()
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	select {
	case err = <-ready:
		if err == nil && ctx.Err() == nil {
			return done, nil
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
	return nil, fmt.Errorf("%s failed before readiness: %w", cmd.Args[0], err)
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

func nativeSSHArgs(ctx context.Context, destination sshio.Destination, prompt func(context.Context, string) ([]byte, error)) ([]string, []byte, error) {
	identities := make([]string, 0, len(destination.IdentityFiles))
	for _, path := range destination.IdentityFiles {
		info, statErr := os.Stat(path)
		if statErr == nil && info.Mode().IsRegular() {
			identities = append(identities, path)
		}
	}
	auth := "password"
	var secret []byte
	var err error
	if len(identities) != 0 {
		auth = "publickey"
		secret, err = prompt(ctx, identities[0])
	} else {
		secret, err = prompt(ctx, "\x00password:"+destination.User+"@"+destination.Host)
	}
	if err != nil {
		return nil, nil, err
	}

	args := []string{
		"--ssh-host", destination.Host,
		"--ssh-port", destination.Port, "--user", destination.User,
		"--auth", auth, "--secret-stdin",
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
	return args, secret, nil
}
