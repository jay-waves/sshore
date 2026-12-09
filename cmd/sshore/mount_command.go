package main

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/jay-waves/sshore/internal/wsl"
)

func runMount(parsed cliArguments) (int, error) {
	endpoint := parsed.operand(0)
	debugf("mount request: endpoint=%s", endpoint)
	if endpoint == "::" {
		return requestReverseMount(parsed)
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
		ReadOnly:       parsed.has("--read-only"),
		IOTimeoutNanos: defaultMountIOTimeout.Nanoseconds(), ExposeMountPaths: remote == "/" || remote == "~"}
	if err := validateMountConfig(o); err != nil {
		return 2, err
	}
	record, err := launchMount(context.Background(), o)
	if err != nil {
		debugf("mount launch failed: host=%s error=%v", host, err)
		return 1, fmt.Errorf("mount %s: %w", host, err)
	}
	debugf("mount ready: host=%s mountpoint=%s", host, record.Mountpoint)
	reportResourceStartup(record)
	fmt.Fprintln(os.Stdout, record.Mountpoint)
	return 0, nil
}

// requestReverseMount lets an attached remote shell ask the local client to export
// its home directory back to the remote host.
func requestReverseMount(parsed cliArguments) (int, error) {
	if !currentShell().Hosted {
		if distro := strings.TrimSpace(os.Getenv("WSL_DISTRO_NAME")); distro != "" {
			return 2, usage("mount :: is unnecessary in WSL %s; Windows drives are available under /mnt (for example /mnt/c). Use `ssho mount HOST` to mount an SSH host.", distro)
		}
		return 2, usage("mount :: is available from an attached remote shell")
	}
	if len(parsed.ssh) != 0 || parsed.has("--read-only") {
		return 2, usage("mount :: does not accept options")
	}

	return requestMountApproval(operation{Kind: "mount-reverse", Path: "/", Name: parsed.value("--name", "")})
}

// A colon before the first path separator qualifies a file endpoint.
func splitMountEndpoint(value string) (string, string, error) {
	if value == "" {
		return "", "", usage("empty file operand; use : to select a local path")
	}
	colon := strings.IndexByte(value, ':')
	slash := strings.IndexAny(value, "/\\")
	drive := colon == 1 && strings.HasPrefix(value[2:], "\\") && ((value[0] >= 'a' && value[0] <= 'z') || (value[0] >= 'A' && value[0] <= 'Z'))
	if colon < 0 || slash >= 0 && slash < colon || drive {
		return "", value, nil
	}
	return splitEndpoint(value)
}
