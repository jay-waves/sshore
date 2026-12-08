// Package shell prepares managed shell and command launches for the target OS.
package shell

import (
	"context"
	_ "embed"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Process is the complete OS launch description shared by pipe and PTY tasks.
type Process struct {
	Program   string
	Args, Env []string
	Dir       string
}

// Build prepares the same shell invocation for either I/O transport.
func Build(env []string, fallbackShell, directory string, argv []string, noLogin, noProfile bool) (Process, error) {
	program, args, err := command(DefaultPath(env, fallbackShell), argv, noLogin, noProfile)
	if err != nil {
		return Process{}, err
	}
	return Process{Program: program, Args: args, Env: StartupEnv(program, env, noProfile), Dir: directory}, nil
}

// ExecCommand starts a pipe-backed process from the shared launch description.
func (p Process) ExecCommand(ctx context.Context) *exec.Cmd {
	cmd := exec.CommandContext(ctx, p.Program, p.Args...)
	ConfigureCommand(cmd)
	cmd.Env, cmd.Dir = p.Env, p.Dir
	return cmd
}

// ValidStartupPath accepts absolute and explicitly relative paths on either supported OS.
func ValidStartupPath(path string) bool {
	if len(path) > 4096 || strings.ContainsAny(path, "\x00\r\n") {
		return false
	}
	for _, prefix := range []string{"/", `\\`, "./", "../", `.\`, `..\`} {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return len(path) >= 3 && strings.ContainsRune("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz", rune(path[0])) &&
		path[1] == ':' && (path[2] == '/' || path[2] == '\\')
}

// Command builds arguments for the default shell and an optional command string.
func command(defaultPath string, argv []string, noLogin, noProfile bool) (string, []string, error) {
	if len(argv) != 0 {
		command := argv[0]
		for _, arg := range argv[1:] {
			if runtime.GOOS == "windows" {
				command += " '" + strings.ReplaceAll(arg, "'", "''") + "'"
			} else {
				command += " " + QuotePOSIX(arg)
			}
		}
		if runtime.GOOS == "windows" {
			name := strings.ToLower(filepath.Base(strings.ReplaceAll(defaultPath, "\\", "/")))
			switch name {
			case "pwsh", "pwsh.exe", "powershell", "powershell.exe":
				return defaultPath, []string{"-NoProfile", "-Command", command + "; exit $LASTEXITCODE"}, nil
			case "cmd", "cmd.exe":
				command = argv[0]
				for _, arg := range argv[1:] {
					command += " " + quoteCmdArg(arg)
				}
				return defaultPath, []string{"/D", "/C", command}, nil
			}
		}
		return defaultPath, []string{"-c", command}, nil
	}
	args, err := startupArgs(runtime.GOOS, defaultPath, noLogin, noProfile)
	return defaultPath, args, err
}

func quoteCmdArg(arg string) string {
	if !strings.ContainsAny(arg, " \t\"&|<>^()") {
		return arg
	}
	return `"` + strings.ReplaceAll(arg, `"`, `\"`) + `"`
}

// ResolveStartupDirectory resolves a validated path using the target OS.
func ResolveStartupDirectory(base, directory string) (string, error) {
	if directory == "" {
		return base, nil
	}
	if !ValidStartupPath(directory) {
		return "", fmt.Errorf("invalid startup directory %q", directory)
	}
	if filepath.IsAbs(directory) {
		return filepath.Clean(directory), nil
	}
	relative := filepath.ToSlash(directory)
	if strings.HasPrefix(relative, "./") || strings.HasPrefix(relative, "../") {
		return filepath.Join(base, directory), nil
	}
	return "", fmt.Errorf("startup directory %q must be absolute or explicitly relative on the target", directory)
}

// startupArgs selects startup mode and optional directory reporting.
func startupArgs(platform, path string, noLogin, noProfile bool) ([]string, error) {
	name := filepath.Base(path)
	if platform == "windows" {
		if noLogin {
			return nil, fmt.Errorf("--no-login requires a Unix shell; use --no-profile to skip Windows shell startup configuration")
		}
		name = strings.ToLower(filepath.Base(strings.ReplaceAll(path, "\\", "/")))
		if !noProfile {
			if name == "pwsh" || name == "pwsh.exe" {
				return []string{"-NoExit", "-Command", pwshDirectoryReporting}, nil
			}
			return nil, nil
		}
		switch name {
		case "pwsh", "pwsh.exe", "powershell", "powershell.exe":
			return []string{"-NoProfile"}, nil
		case "cmd", "cmd.exe":
			return []string{"/D"}, nil
		default:
			return nil, fmt.Errorf("--no-profile is unsupported for shell %q", path)
		}
	}
	if noProfile {
		switch name {
		case "bash":
			return []string{"--noprofile", "--norc", "-i"}, nil
		case "zsh":
			return []string{"-f", "-i"}, nil
		case "fish":
			return []string{"--no-config", "-i"}, nil
		case "sh":
			return []string{"-i"}, nil
		default:
			return nil, fmt.Errorf("--no-profile is unsupported for shell %q", path)
		}
	}
	if noLogin {
		return []string{"-i"}, nil
	}
	switch name {
	case "bash", "zsh", "fish", "sh", "dash", "ash", "ksh":
		return []string{"-l", "-i"}, nil
	default:
		return nil, fmt.Errorf("login startup is unsupported for shell %q; use --no-login for ordinary interactive startup", path)
	}
}

// -Command runs after the user's profiles in the same interactive runspace.
//
//go:embed pwsh_directory.ps1
var pwshDirectoryReporting string

// StartupEnv preserves inherited variables except sh's optional startup hook.
func StartupEnv(path string, env []string, noProfile bool) []string {
	if runtime.GOOS != "linux" || !noProfile || filepath.Base(path) != "sh" {
		return env
	}
	filtered := make([]string, 0, len(env))
	for _, item := range env {
		if !strings.HasPrefix(item, "ENV=") {
			filtered = append(filtered, item)
		}
	}
	return filtered
}
