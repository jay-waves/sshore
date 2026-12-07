package main

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

func packageInstallers(version string) (string, error) {
	var sums string
	for _, packager := range []string{"deb", "rpm", "msi"} {
		target := filepath.Join("packages", fmt.Sprintf("ssho_%s_%s", version, installerSuffix(packager)))
		if err := packageNative(version, packager, target); err != nil {
			return "", err
		}
		checksum, err := checksumFile(target)
		if err != nil {
			return "", err
		}
		sums += checksum
		if packager == "msi" {
			bundle := filepath.Join("packages", fmt.Sprintf("ssho_%s_windows_amd64_setup.exe", version))
			if err := packageBundle(version, target, bundle); err != nil {
				return "", err
			}
			checksum, err := checksumFile(bundle)
			if err != nil {
				return "", err
			}
			sums += checksum
		}
	}
	return sums, nil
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
	winFSP := os.Getenv("SSHO_WINFSP_MSI")
	if winFSP == "" {
		return fmt.Errorf("SSHO_WINFSP_MSI must name the verified WinFsp MSI used by the Windows bundle")
	}
	if err := os.MkdirAll("dist", 0755); err != nil {
		return err
	}
	destination := filepath.Join("dist", "winfsp.msi")
	sourceInfo, err := os.Stat(winFSP)
	if err != nil {
		return err
	}
	if destinationInfo, err := os.Stat(destination); err != nil || !os.SameFile(sourceInfo, destinationInfo) {
		if err := copyFileToPath(destination, winFSP); err != nil {
			return err
		}
	}
	cmd := exec.Command("wix", "build", "packaging/windows/Bundle.wxs",
		"-d", "Version="+version, "-d", "SshoMsi="+filepath.Clean(msi),
		"-ext", "WixToolset.Bal.wixext", "-o", target)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func copyFileToPath(destination, source string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(destination)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func checksumFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x  %s\n", hash.Sum(nil), filepath.Base(path)), nil
}
