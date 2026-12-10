package main

import (
	"archive/zip"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}

func validBuildVersion(version string) bool {
	major, rest, ok := strings.Cut(version, ".")
	if !ok {
		return false
	}
	minor, patch, ok := strings.Cut(rest, ".")
	if !ok {
		return false
	}
	for _, part := range []string{major, minor, patch} {
		if part == "" || len(part) > 1 && part[0] == '0' {
			return false
		}
		for _, c := range part {
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	return true
}

func buildBinaryName(target string) string {
	if target == "windows" {
		return "ssho.exe"
	}
	return "ssho"
}

func run(args []string) error {
	if len(args) > 0 && args[0] == "windivert" {
		if len(args) != 3 {
			return fmt.Errorf("usage: go run ./scripts windivert <archive> <destination>")
		}
		return extractWinDivert(args[1], args[2])
	}
	if len(args) > 0 && args[0] == "go" {
		if len(args) == 1 {
			return fmt.Errorf("usage: go run ./scripts go <command> [args...]")
		}
		return withPatchedModules(func(workspace string) error {
			return workspaceGo(workspace, args[1:]...).Run()
		})
	}
	var tag string
	switch len(args) {
	case 0:
		cmd := exec.Command("git", "describe", "--tags", "--abbrev=0", "--match", "v[0-9]*.[0-9]*.[0-9]*", "--match", "o[0-9]*.[0-9]*.[0-9]*", "--exclude", "*-*", "--exclude", "*+*")
		cmd.Stderr = os.Stderr
		out, err := cmd.Output()
		if err != nil {
			return err
		}
		tag = strings.TrimSpace(string(out))
	case 1:
		tag = args[0]
	default:
		return fmt.Errorf("usage: go run ./scripts [version]")
	}
	version := strings.TrimLeft(tag, "vo")
	if !validBuildVersion(version) || tag != version && tag != "v"+version && tag != "o"+version {
		return fmt.Errorf("invalid release version %q", tag)
	}
	return buildPackages(version)
}

func extractWinDivert(archive, destination string) error {
	z, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer z.Close()
	want := map[string]string{
		"WinDivert-2.2.2-A/x64/WinDivert.dll":   "WinDivert.dll",
		"WinDivert-2.2.2-A/x64/WinDivert64.sys": "WinDivert64.sys",
		"WinDivert-2.2.2-A/LICENSE":             "WinDivert-LICENSE.txt",
		"WinDivert-2.2.2-A/README":              "WinDivert-README.txt",
	}
	if err := os.MkdirAll(destination, 0755); err != nil {
		return err
	}
	for _, entry := range z.File {
		name, ok := want[entry.Name]
		if !ok {
			continue
		}
		r, err := entry.Open()
		if err != nil {
			return err
		}
		out, err := os.Create(filepath.Join(destination, name))
		if err != nil {
			r.Close()
			return err
		}
		_, copyErr := io.Copy(out, r)
		closeErr := out.Close()
		r.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		delete(want, entry.Name)
	}
	if len(want) != 0 {
		return fmt.Errorf("WinDivert archive is missing required files")
	}
	return nil
}

func buildPackages(version string) error {
	for _, dir := range []string{"dist", "packages"} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	if err := withPatchedModules(func(workspace string) error {
		for _, target := range []string{"linux", "windows"} {
			binary := filepath.Join("dist", buildBinaryName(target))
			ldflags := "-s -w -X main.version=" + version
			cmd := workspaceGo(workspace, "build", "-trimpath", "-ldflags", ldflags, "-o", binary, "./cmd/sshore")
			cmd.Env = append(cmd.Env, "CGO_ENABLED=0", "GOARCH=amd64", "GOOS="+target)
			if err := cmd.Run(); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return packageInstallers(version)
}
