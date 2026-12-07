package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/jay-waves/sshore/internal/sys"
)

type resetPaths struct {
	state, account, legacy string
}

func requireLocalMaintenance(command string) error {
	if shellIDFromEnvironment() != 0 || taskNumber(os.Getenv("SSHO")) != 0 {
		return fmt.Errorf("run %s outside managed shells; it ends their tasks", command)
	}
	return nil
}

// Resolve the running daemon's state directory before shutdown removes its record.
func prepareReset() (resetPaths, error) {
	root, err := statePath("")
	if err != nil {
		return resetPaths{}, err
	}
	account, err := daemonLocation()
	if err != nil {
		return resetPaths{}, err
	}
	root, err = validateResetDirectory(root)
	if err != nil {
		return resetPaths{}, err
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return resetPaths{}, err
	}
	legacy := filepath.Join(base, "ssho")
	if filepath.Clean(legacy) != filepath.Clean(root) && !resetContains(legacy, account) {
		legacy, err = validateResetDirectory(legacy)
		if err != nil {
			return resetPaths{}, err
		}
	} else {
		legacy = ""
	}
	return resetPaths{state: root, account: account, legacy: legacy}, nil
}

// clear runs with startup and owner locked. The history lock lives outside
// state so reset can remove the complete state directory while holding it.
func (p resetPaths) clear() error {
	historyPath, err := historyLockPath()
	if err != nil {
		return err
	}
	history, err := lockStateFile(historyPath)
	if err != nil {
		return err
	}
	defer history.Close()
	if err := os.RemoveAll(p.state); err != nil {
		return err
	}
	if p.legacy != "" && filepath.Clean(p.legacy) != filepath.Clean(p.state) {
		if err := os.RemoveAll(p.legacy); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(p.account, "daemon.json")); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// State roots must be dedicated directories, never a home directory,
// filesystem root, or an ancestor containing the installed executable.
func validateResetDirectory(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	if absolute == filepath.Dir(absolute) || resetContains(absolute, home) || resetContains(absolute, executable) {
		return "", fmt.Errorf("refusing to reset unsafe state directory: %s", path)
	}
	info, err := os.Lstat(absolute)
	if os.IsNotExist(err) {
		return absolute, nil
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("reset requires a real application directory: %s", path)
	}
	return absolute, sys.EnsurePrivateStatePath(absolute, true)
}

func resetContains(parent, path string) bool {
	relative, err := filepath.Rel(parent, path)
	return err == nil && filepath.IsLocal(relative)
}

func resetRemoteState(snapshot daemonSnapshot) error {
	paths, err := prepareReset()
	if err != nil {
		return err
	}
	startup, err := daemonFileLock("startup")
	if err != nil {
		return err
	}
	defer startup.Close()
	if snapshot.Instance != "" {
		if err := requestDaemonShutdown(snapshot); err != nil {
			return err
		}
	} else if _, err := existingDaemonRecord(); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		return fmt.Errorf("remote daemon changed; review again")
	}
	owner, err := daemonFileLock("owner")
	if err != nil {
		return err
	}
	defer owner.Close()
	return paths.clear()
}
