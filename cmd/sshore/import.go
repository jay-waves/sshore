package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/jay-waves/sshore/internal/sys"
)

func validateImportHost(host string) error {
	if host == "." || host == ".." {
		return usage("import requires an SSH host")
	}
	return validateHostOperand("import", host)
}

func prepareImportDirectory(kind, host string) (string, error) {
	dir, err := sys.ExpandHome(filepath.Join("~", ".ssho", kind, host))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	return dir, nil
}

func importHomeMountpoint(host string) (string, error) {
	parent, err := prepareImportDirectory("n", host)
	if err != nil {
		return "", err
	}
	point := filepath.Join(parent, "home")
	if runtime.GOOS != "windows" {
		if err := os.Mkdir(point, 0700); err != nil && !os.IsExist(err) {
			return "", err
		}
	}
	return point, nil
}

func runImport(parsed cliArguments) (int, error) {
	host := parsed.operand(0)
	if host == "::" {
		return runRemoteImport(parsed)
	}
	if strings.HasSuffix(host, "://") {
		return startNetworkImport(strings.TrimSuffix(host, "://"), parsed.ssh)
	}
	if err := validateImportHost(host); err != nil {
		return 2, err
	}
	point, err := importHomeMountpoint(host)
	if err != nil {
		return 1, err
	}
	o := ftpOptions{Host: host, Remote: "~", Mountpoint: point, SSH: parsed.ssh,
		IOTimeoutNanos: defaultMountIOTimeout.Nanoseconds(), ImportHome: true}
	if err := validateMountConfig(o); err != nil {
		return 2, err
	}
	code, err := executeMount(o)
	if err != nil {
		return 1, fmt.Errorf("import %s: %w", host, err)
	}
	if code != 0 {
		return code, nil
	}
	fmt.Fprintln(os.Stdout, point)
	return 0, nil
}
