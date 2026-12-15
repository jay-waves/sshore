package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

const sharedTests = "CLI|ServiceProtocol|ShellStartupExpiresWithoutAttachment|" +
	"MountDirectoryWatch|MountRealPathStat|MountCombinedAttributes|MountRemovesFilesAndEmptyDirectories|ReadOnlyMountRejectsServerMutation|" +
	"SSHHostCertificateTrust|SSHFileTrust|SSHPublicKeyAuthentication"

func buildIntegration(args []string) error {
	if len(args) != 1 && !(len(args) == 2 && args[1] == "--ci" && runtime.GOOS == "linux") {
		return fmt.Errorf("usage: go run ./scripts test-build DIR [--ci]")
	}
	dir := args[0]
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	var platform string
	switch runtime.GOOS {
	case "windows":
		platform = "WindowsConPTY|WindowsInventoryReadPreservesDatabasePermissions|WindowsBreakaway|" +
			"WindowsInstallWaitsForExecutable|WindowsMount|WindowsMountFileOperations"
		for _, name := range []string{"ssho-native.dll", "ssho.sxs", "WinDivert64.sys"} {
			data, err := os.ReadFile(filepath.Join("dist", name))
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, name), data, 0644); err != nil {
				return err
			}
		}
	case "linux":
		platform = "OpenSSH|ShellCgroup|TmuxSession|TmuxSlowAttach|MountWorkerShutdown|MountEndMarkers|LiveLinuxReverseEBPFRedirect"
	default:
		return fmt.Errorf("unsupported integration host %s", runtime.GOOS)
	}
	if err := os.WriteFile(filepath.Join(dir, "pattern"), []byte("^Test("+sharedTests+"|"+platform+")$"), 0644); err != nil {
		return err
	}
	return withPatchedModules(func(workspace string) error {
		if len(args) == 2 {
			if err := workspaceGo(workspace, "test", "./...").Run(); err != nil {
				return err
			}
			cmd := exec.Command("go", "-C", "sftp", "test", "./...")
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			if err := cmd.Run(); err != nil {
				return err
			}
		}
		// gcompat re-execs the musl loader, changing /proc/self/exe and
		// breaking daemon re-exec and executable-relative native libraries.
		if runtime.GOOS == "linux" && os.Getenv("SSHO_TEST_ALPINE") == "1" {
			if err := os.Setenv("GOFLAGS", os.Getenv("GOFLAGS")+" -ldflags=-I=/lib/ld-musl-x86_64.so.1"); err != nil {
				return err
			}
		}
		if err := buildTestClients(workspace, dir); err != nil {
			return err
		}
		test := "integration.test"
		if runtime.GOOS == "windows" {
			test += ".exe"
		}
		return workspaceGo(workspace, "test", "-tags=integration", "-c", "-o", filepath.Join(dir, test), "./tests/integration").Run()
	})
}

func buildTestClients(workspace, dir string) error {
	if err := buildLinuxNative(dir); err != nil {
		return err
	}
	binary := filepath.Join(dir, buildBinaryName(runtime.GOOS))
	if err := workspaceGo(workspace, "build", "-o", binary, "./cmd/sshore").Run(); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		return workspaceGo(workspace, "build", "-tags=testclock", "-o", filepath.Join(dir, "fast-daemon.exe"), "./cmd/sshore").Run()
	}
	return nil
}
