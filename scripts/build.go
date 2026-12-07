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

func buildTargetArch(target string) string {
	switch target {
	case "linux", "windows":
		return "amd64"
	case "darwin":
		return "arm64"
	default:
		return ""
	}
}

func buildArchiveName(version, prefix, target string) string {
	extension := ".tar.gz"
	if target == "windows" {
		extension = ".zip"
	}
	name := "ssho_"
	if prefix != "v" {
		name += prefix
	}
	return name + version + "_" + target + "_" + buildTargetArch(target) + extension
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
	prefix := "v"
	if strings.HasPrefix(tag, "o") {
		prefix = "o"
	}
	version := strings.TrimPrefix(tag, prefix)
	if !validBuildVersion(version) {
		return fmt.Errorf("invalid release version %q", tag)
	}
	return buildPackages(version, prefix)
}

func buildPackages(version, prefix string) error {
	for _, dir := range []string{"dist", "packages"} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	var sums strings.Builder
	err := withPatchedModules(func(workspace string) error {
		for _, target := range []string{"linux", "windows", "darwin"} {
			archive, checksum, err := build(version, prefix, target, workspace)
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
	if prefix == "v" {
		installerSums, err := packageInstallers(version)
		if err != nil {
			return err
		}
		sums.WriteString(installerSums)
	}
	manifest := filepath.Join("packages", "SHA256SUMS")
	return os.WriteFile(manifest, []byte(sums.String()), 0644)
}

func build(version, prefix, target, workspace string) (string, string, error) {
	name, arch := buildBinaryName(target), buildTargetArch(target)
	binaryDir := "dist"
	if target == "darwin" {
		binaryDir = filepath.Join(binaryDir, target+"_"+arch)
	}
	binary := filepath.Join(binaryDir, name)
	ldflags := "-s -w -X main.version=" + version
	cmd := workspaceGo(workspace, "build", "-trimpath", "-ldflags", ldflags, "-o", binary, "./cmd/sshore")
	cmd.Env = append(cmd.Env, "CGO_ENABLED=0", "GOARCH="+arch, "GOOS="+target)
	if err := cmd.Run(); err != nil {
		return "", "", err
	}
	archive := filepath.Join("packages", buildArchiveName(version, prefix, target))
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
		windivertDLL := os.Getenv("SSHO_WINDIVERT_DLL")
		windivertDriver := os.Getenv("SSHO_WINDIVERT_SYS")
		windivertLicense := os.Getenv("SSHO_WINDIVERT_LICENSE")
		windivertReadme := os.Getenv("SSHO_WINDIVERT_README")
		if windivertDLL == "" || windivertDriver == "" || windivertLicense == "" || windivertReadme == "" {
			return fmt.Errorf("SSHO_WINDIVERT_DLL, SSHO_WINDIVERT_SYS, SSHO_WINDIVERT_LICENSE, and SSHO_WINDIVERT_README must name the official WinDivert runtime files")
		}
		files = append(files, struct{ path, name string }{windivertDLL, "WinDivert.dll"})
		files = append(files, struct{ path, name string }{windivertDriver, "WinDivert64.sys"})
		files = append(files, struct{ path, name string }{windivertLicense, "WinDivert-LICENSE.txt"})
		files = append(files, struct{ path, name string }{windivertReadme, "WinDivert-README.txt"})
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
