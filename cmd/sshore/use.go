package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func useMountpoint(host string) (string, error) {
	if strings.ContainsAny(host, `/\\`) || host == "." || host == ".." {
		return "", usage("use requires a simple SSH host name")
	}
	root, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	parent := filepath.Join(root, "ssho", "n")
	if err := os.MkdirAll(parent, 0700); err != nil {
		return "", err
	}
	point := filepath.Join(parent, host)
	if runtime.GOOS != "windows" {
		if err := os.Mkdir(point, 0700); err != nil && !os.IsExist(err) {
			return "", err
		}
	}
	return point, nil
}

func runUse(parsed cliArguments) (int, error) {
	host := parsed.operand(0)
	point, err := useMountpoint(host)
	if err != nil {
		return 1, err
	}
	o := ftpOptions{Host: host, Remote: "~", Mountpoint: point, SSH: parsed.ssh,
		IOTimeoutNanos: defaultMountIOTimeout.Nanoseconds()}
	if err := validateMountConfig(o); err != nil {
		return 2, err
	}
	code, err := executeMount(o)
	if err != nil {
		return 1, fmt.Errorf("use %s: %w", host, err)
	}
	if code != 0 {
		return code, nil
	}
	fmt.Fprintln(os.Stdout, point)
	return 0, nil
}
