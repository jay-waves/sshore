package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
)

func runNativeTunnelConfig(ctx context.Context, tunnel tunConfig) (int, error) {
	if err := tunnel.validate(); err != nil {
		return 2, err
	}
	if tunnel.WSL {
		key := nativeTunnelResource(sshio.Destination{Host: tunnel.Host, Port: "wsl"}, tunnel)
		return launchNativeTunnel(ctx, []string{
			"--wsl", tunnel.Host, "--local-port", "0",
			"--target-host", tunnel.Target.String(), "--protocol", tunnel.Protocol,
			"--resource", key,
		}, nil)
	}
	destination, err := sshio.ResolveDirectDestination(ctx, sshio.Options{
		Host: tunnel.Host,
		Args: tunnel.SSH,
	})
	if err != nil {
		return 2, err
	}
	key := nativeTunnelResource(destination, tunnel)
	args, secret, err := nativeSSHArgs(ctx, destination, promptSSHSecret)
	if err != nil {
		return 1, err
	}
	defer clear(secret)
	if tunnel.NoReconnect {
		args = append(args, "--no-reconnect")
	}
	args = append(args, "--local-port", "0", "--target-host", tunnel.Target.String(), "--protocol", tunnel.Protocol)
	args = append(args, "--resource", key)
	input := append(secret, '\n')
	if cap(secret) < len(input) {
		clear(secret)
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
	args, secret, err := nativeSSHArgs(ctx, destination, prompt)
	if err != nil {
		return netip.Addr{}, nil, nil, err
	}
	defer clear(secret)
	if bytes.ContainsAny(secret, "\r\n") {
		return netip.Addr{}, nil, nil, fmt.Errorf("invalid multiline SSH secret")
	}
	args = append(args, "--resource", key,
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

func nativeSSHArgs(ctx context.Context, destination sshio.Destination, prompt func(context.Context, string) ([]byte, error)) ([]string, []byte, error) {
	keys, err := destination.NativeHostKeys()
	if err != nil {
		return nil, nil, err
	}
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
		passphrase, err := prompt(ctx, identities[0])
		if err != nil {
			return nil, nil, err
		}
		defer clear(passphrase)
		var keyErr error
		for _, path := range identities {
			key, err := sshio.NativeIdentity(path, passphrase)
			if err != nil {
				keyErr = err
				continue
			}
			if len(secret) != 0 {
				secret = append(secret, ' ')
			}
			secret = base64.StdEncoding.AppendEncode(secret, key)
			clear(key)
		}
		if len(secret) == 0 {
			return nil, nil, keyErr
		}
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
	var algorithms []string
	for _, key := range keys {
		algo := key.Type()
		switch algo {
		case "ssh-rsa":
			algo = "rsa-sha2-512,rsa-sha2-256"
		case "ssh-ed25519", "ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521":
		default:
			continue
		}
		if !slices.Contains(algorithms, algo) {
			algorithms = append(algorithms, algo)
		}
		args = append(args, "--host-key-sha256", fmt.Sprintf("%x", sha256.Sum256(key.Marshal())))
	}
	if len(algorithms) == 0 {
		clear(secret)
		return nil, nil, fmt.Errorf("no supported SSH host key for %s", destination.Host)
	}
	args = append(args, "--host-key-algorithms", strings.Join(algorithms, ","))
	return args, secret, nil
}
