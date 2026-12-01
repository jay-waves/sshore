package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/jay-waves/sshore/internal/release"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}

func run(args []string) error {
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
		cmd := exec.Command("git", "describe", "--tags", "--abbrev=0", "--match", "v[0-9]*.[0-9]*.[0-9]*", "--exclude", "*-*", "--exclude", "*+*")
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
	version := strings.TrimPrefix(tag, "v")
	if !release.Valid(version) {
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
	var sums strings.Builder
	err := withPatchedModules(func(workspace string) error {
		for _, target := range []string{"linux", "windows", "darwin"} {
			archive, checksum, err := build(version, target, workspace)
			if err != nil {
				return err
			}
			sums.WriteString(checksum)
			fmt.Println(archive)
		}
		return nil
	})
	if err != nil {
		return err
	}
	manifest := filepath.Join("packages", "SHA256SUMS")
	return os.WriteFile(manifest, []byte(sums.String()), 0644)
}

func build(version, target, workspace string) (string, string, error) {
	name, ext := release.BinaryName(target), ".tar.gz"
	if target == "windows" {
		ext = ".zip"
	}
	arch := "amd64"
	binaryDir := "dist"
	if target == "darwin" {
		arch = "arm64"
		binaryDir = filepath.Join(binaryDir, "darwin_arm64")
	}
	binary := filepath.Join(binaryDir, name)
	cmd := workspaceGo(workspace, "build", "-trimpath", "-ldflags", "-s -w -X main.version="+version, "-o", binary, "./cmd/sshore")
	cmd.Env = append(cmd.Env, "CGO_ENABLED=0", "GOARCH="+arch, "GOOS="+target)
	if err := cmd.Run(); err != nil {
		return "", "", err
	}
	archive := filepath.Join("packages", "sshore_"+version+"_"+target+"_"+arch+ext)
	f, err := os.Create(archive)
	if err != nil {
		return "", "", err
	}
	hash := sha256.New()
	err = pack(io.MultiWriter(f, hash), binary, target)
	closeErr := f.Close()
	if err != nil {
		return "", "", err
	}
	if closeErr != nil {
		return "", "", closeErr
	}
	return archive, fmt.Sprintf("%x  %s\n", hash.Sum(nil), filepath.Base(archive)), nil
}

func pack(w io.Writer, binary, target string) error {
	files := []struct{ path, name string }{
		{binary, filepath.Base(binary)},
		{"LICENSE.txt", "LICENSE"},
		{filepath.Join("docs", "THIRD_PARTY_LICENSES.txt"), "THIRD_PARTY_LICENSES.txt"},
	}
	if target == "windows" {
		z := zip.NewWriter(w)
		for _, file := range files {
			entry, err := z.Create(file.name)
			if err != nil {
				return err
			}
			if err := copyFile(entry, file.path); err != nil {
				return err
			}
		}
		return z.Close()
	}
	gz := gzip.NewWriter(w)
	t := tar.NewWriter(gz)
	for _, file := range files {
		info, err := os.Stat(file.path)
		if err != nil {
			return err
		}
		mode := int64(0644)
		if file.path == binary {
			mode = 0755
		}
		if err := t.WriteHeader(&tar.Header{Name: file.name, Mode: mode, Size: info.Size()}); err != nil {
			return err
		}
		if err := copyFile(t, file.path); err != nil {
			return err
		}
	}
	if err := t.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func copyFile(w io.Writer, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}
