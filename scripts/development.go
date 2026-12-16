package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

func development(args []string) error {
	dir, err := filepath.Abs("dist/dev")
	if err != nil {
		return err
	}
	if err := buildLinuxNative(dir); err != nil {
		return err
	}
	binary := filepath.Join(dir, buildBinaryName(runtime.GOOS))
	if err := withPatchedModules(func(workspace string) error {
		return workspaceGo(workspace, "build", "-o", binary, "./cmd/sshore").Run()
	}); err != nil {
		return err
	}
	if len(args) == 0 {
		fmt.Println(binary)
		return nil
	}
	cmd := exec.Command(binary, args...)
	cmd.Env = append(os.Environ(), "SSHO_HOME="+filepath.Join(dir, "home"), "SSHO_ID=")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// Run local scenarios without requiring an installed client, SSH host or driver.
func integration(args []string) error {
	suites := map[string]string{
		"shell":  "^Test(ShellStartupExpiresWithoutAttachment|WindowsConPTY|WindowsBreakaway|ServiceProtocol)$",
		"tunnel": "^TestTunnel",
		"mount":  "^Test(MountEndMarkers|MountDirectoryWatch|MountRealPathStat|MountCombinedAttributes|MountRemovesFilesAndEmptyDirectories|ReadOnlyMountRejectsServerMutation|RejectedMountClosesDataStream)$",
	}
	if len(args) != 1 || suites[args[0]] == "" {
		return fmt.Errorf("usage: go run ./scripts test shell|tunnel|mount")
	}
	dir, err := os.MkdirTemp("", "ssho-test-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	return withPatchedModules(func(workspace string) error {
		if args[0] == "tunnel" && runtime.GOOS == "linux" {
			if err := buildLinuxNative(dir); err != nil {
				return err
			}
			test := filepath.Join(dir, "udp.test")
			if err := workspaceGo(workspace, "test", "-tags=integration", "-c", "-o", test, "./internal/tun/ebpf_linux").Run(); err != nil {
				return err
			}
			udp := exec.Command(test)
			udp.Stdout, udp.Stderr = os.Stdout, os.Stderr
			if err := udp.Run(); err != nil {
				return err
			}
		}
		cmd := workspaceGo(workspace, "test", "-count=1", "-tags=integration", "-run", suites[args[0]], "./tests/integration")
		cmd.Env = append(cmd.Env, "SSHO_HOME="+filepath.Join(dir, "home"), "SSHO_ID=")
		if args[0] == "shell" {
			binary := filepath.Join(dir, buildBinaryName(runtime.GOOS))
			if runtime.GOOS == "windows" {
				for _, name := range []string{"ssho-native.dll", "ssho.sxs"} {
					data, err := os.ReadFile(filepath.Join("dist", name))
					if err != nil {
						return err
					}
					if err := os.WriteFile(filepath.Join(dir, name), data, 0644); err != nil {
						return err
					}
				}
				nativeDLL, err := filepath.Abs(filepath.Join("dist", "ssho-native.dll"))
				if err != nil {
					return err
				}
				cmd.Env = append(cmd.Env, "SSHO_NATIVE_DLL="+nativeDLL)
			}
			if err := buildTestClients(workspace, dir); err != nil {
				return err
			}
			cmd.Env = append(cmd.Env, "SSHO_TEST_CLIENT="+binary)
			if runtime.GOOS == "windows" {
				fast := filepath.Join(dir, "fast-daemon.exe")
				cmd.Env = append(cmd.Env, "SSHO_TEST_WINDOWS_CLIENT="+binary, "SSHO_TEST_FAST_DAEMON="+fast)
			}
		}
		return cmd.Run()
	})
}
