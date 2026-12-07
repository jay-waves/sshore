package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func packageInstallers(version string) error {
	for _, packager := range []string{"deb", "rpm", "msi"} {
		target := filepath.Join("packages", fmt.Sprintf("ssho_%s_%s", version, installerSuffix(packager)))
		if err := packageNative(version, packager, target); err != nil {
			return err
		}
		if packager == "msi" {
			bundle := filepath.Join("packages", fmt.Sprintf("ssho_%s_windows_amd64_setup.exe", version))
			if err := packageBundle(version, target, bundle); err != nil {
				return err
			}
		}
	}
	return nil
}

func installerSuffix(packager string) string {
	switch packager {
	case "deb":
		return "linux_amd64.deb"
	case "rpm":
		return "linux_amd64.rpm"
	case "msi":
		return "windows_amd64.msi"
	default:
		panic("unknown installer packager")
	}
}

func packageNative(version, packager, target string) error {
	cmd := exec.Command("go", "run", "github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.49.0", "pkg",
		"--config", "packaging/linux/nfpm.yaml", "--packager", packager, "--target", target)
	cmd.Env = append(os.Environ(), "VERSION="+version)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func packageBundle(version, msi, target string) error {
	cmd := exec.Command("wix", "build", "packaging/windows/Bundle.wxs",
		"-arch", "x64", "-d", "Version="+version, "-d", "SshoMsi="+filepath.Clean(msi),
		"-ext", "WixToolset.BootstrapperApplications.wixext/5.0.2", "-o", target)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}
