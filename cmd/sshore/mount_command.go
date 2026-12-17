package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/jay-waves/sshore/internal/mnt"
	"github.com/jay-waves/sshore/internal/wsl"
)

func runMount(parsed cliArguments) (int, error) {
	// Consume the managed PowerShell request before starting any workers.
	enter := os.Getenv("SSHO_PWSH_MOUNT") == "1"
	if enter {
		os.Unsetenv("SSHO_PWSH_MOUNT")
	}
	printImport := func(path string) {
		if enter {
			fmt.Fprint(os.Stdout, "ssho:cd:")
		}
		fmt.Fprintln(os.Stdout, path)
	}
	endpoint := parsed.operand(0)
	debugf("mount request: endpoint=%s", endpoint)
	host, remote := "", ""
	var err error
	if !strings.ContainsAny(endpoint, ":/\\") {
		host = endpoint
	} else {
		host, remote, err = splitMountEndpoint(endpoint)
	}
	if err != nil {
		return 2, err
	}
	target := parsed.operand(1)
	if host == "local" {
		if parsed.has("--no-reconnect") {
			return 2, usage("--no-reconnect requires a direct SSH mount")
		}
		if target == "" || target == "local" {
			return 2, usage("a local mount source requires an explicit remote host")
		}
		if err := validateHostOperand("mount", target); err != nil {
			return 2, err
		}
		if parsed.has("--read-only") {
			return 2, usage("mount local HOST does not accept --read-only")
		}
		if endpoint != "local" && !filepath.IsAbs(remote) {
			return 2, usage("local: requires an absolute directory path")
		}
		source, isHome, err := localMountSource(remote)
		if err != nil {
			return 1, err
		}
		hostname := localHostname()
		if hostname == "" || strings.ContainsAny(hostname, "/\\\x00\r\n") {
			return 1, fmt.Errorf("cannot determine this client's hostname")
		}
		wd, err := os.Getwd()
		if err != nil {
			return 1, err
		}
		o := ftpOptions{Host: target, SSH: parsed.ssh, SSHDirectory: wd, Remote: "/", ExportHost: hostname,
			LocalSource: source, ExcludeMountTree: isHome,
			IOTimeoutNanos: defaultMountIOTimeout.Nanoseconds()}
		if err := validateMountConfig(o); err != nil {
			return 2, err
		}
		record, err := launchMount(context.Background(), o)
		if err != nil {
			return 1, fmt.Errorf("reverse mount %s: %w", target, err)
		}
		reportResourceStartup(record)
		fmt.Fprintln(os.Stdout, record.Mountpoint)
		return 0, nil
	}
	if len(parsed.operands) > 1 && target != "local" {
		return 2, usage("a remote mount source requires a local target")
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
			if parsed.has("--no-reconnect") {
				return 2, usage("--no-reconnect requires a direct SSH mount")
			}
			if len(parsed.ssh) != 0 || parsed.has("--read-only") {
				return 2, usage("WSL UNC paths do not support SSH or --read-only mount options")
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
			printImport(unc)
			return 0, nil
		}
	}
	o := ftpOptions{Host: host, Remote: remote, SSH: parsed.ssh, NoReconnect: parsed.has("--no-reconnect"),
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
	printImport(record.Mountpoint)
	return 0, nil
}

func localMountSource(path string) (string, bool, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false, err
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return "", false, err
	}
	if path == "" {
		return home, true, nil
	}
	source, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false, err
	}
	// The SFTP home export hides managed directories only at its root.
	if rel, err := filepath.Rel(home, source); err == nil {
		if rel == "." {
			return home, true, nil
		}
		first, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
		if mnt.IsMountManagementName(first) {
			return "", false, fmt.Errorf("cannot export an ssho management directory")
		}
	}
	if rel, err := filepath.Rel(source, home); err == nil && filepath.IsLocal(rel) {
		return "", false, fmt.Errorf("cannot export an ancestor of the home directory")
	}
	return source, false, nil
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
