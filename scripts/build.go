package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

func buildLinuxNative(outputDir string) error {
	if runtime.GOOS != "linux" {
		return nil
	}
	configure := exec.Command("cmake", "--preset", "linux-x64")
	configure.Stderr = os.Stderr
	if err := configure.Run(); err != nil {
		return err
	}
	build := exec.Command("cmake", "--build", "--preset", "linux-x64")
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		return err
	}
	install := exec.Command("cmake", "--install", "target/linux-x64", "--component", "ssho", "--prefix", outputDir)
	install.Stderr = os.Stderr
	return install.Run()
}

func run(args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "linux-native":
			return buildLinuxNative("dist")
		case "dev":
			return development(args[1:])
		case "test-build":
			return buildIntegration(args[1:])
		case "test":
			return integration(args[1:])
		}
	}
	if len(args) > 0 && args[0] == "go" {
		if len(args) == 1 {
			return fmt.Errorf("usage: go run ./scripts go <command> [args...]")
		}
		// Only the legacy mount fixtures import the patched Go SFTP module.
		fixtures := false
		for _, arg := range args[2:] {
			target := filepath.ToSlash(arg)
			if target == "./..." || strings.HasPrefix(target, "./tests/") || strings.Contains(target, "/sshore/tests/") {
				fixtures = true
			}
		}
		return withPatchedModules(fixtures, func(workspace string) error {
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

func buildPackages(version string) error {
	for _, dir := range []string{"dist", "packages"} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		return fmt.Errorf("unsupported installer platform %s", runtime.GOOS)
	}
	if err := buildLinuxNative("dist"); err != nil {
		return err
	}
	if err := withPatchedModules(false, func(workspace string) error {
		binary := filepath.Join("dist", buildBinaryName(runtime.GOOS))
		ldflags := "-s -w -X main.version=" + version
		cmd := workspaceGo(workspace, "build", "-trimpath", "-ldflags", ldflags, "-o", binary, "./cmd/sshore")
		cmd.Env = append(cmd.Env, "CGO_ENABLED=0", "GOARCH=amd64", "GOOS="+runtime.GOOS)
		return cmd.Run()
	}); err != nil {
		return err
	}
	return packageInstallers(version)
}
