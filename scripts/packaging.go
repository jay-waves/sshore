package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

func packageInstallers(version string) error {
	base := filepath.Join("packages", "ssho_"+version+"_"+runtime.GOOS+"_amd64.")
	if runtime.GOOS == "windows" {
		return runPackager(version, "github.com/jkroepke/msi-builder/cmd/msi-builder@v1.2.0",
			"build", "--var", "VERSION="+version, "-o", base+"msi", "packaging/windows/msi.yaml")
	}
	for _, format := range []string{"deb", "rpm"} {
		if err := runPackager(version, "github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.49.0",
			"pkg", "--config", "packaging/linux/nfpm.yaml",
			"--packager", format, "--target", base+format); err != nil {
			return err
		}
	}
	return nil
}

func runPackager(version string, args ...string) error {
	cmd := exec.Command("go", append([]string{"run"}, args...)...)
	cmd.Env = append(os.Environ(), "VERSION="+version)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}
