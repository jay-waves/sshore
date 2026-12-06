package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	deployment "github.com/jay-waves/sshore/internal/release/remote"
	"github.com/jay-waves/sshore/internal/sys"
)

func resetCachePath() (string, error) {
	home, err := sshoHomePath()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "releases"), nil
}

type resetPaths struct {
	state, cache, account, legacy, legacyCache string
	customState                                bool
}

func requireLocalMaintenance(command string) error {
	if deployedStateRoot() != "" {
		return fmt.Errorf("%s applies to the installed client", command)
	}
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
	cache, err := resetCachePath()
	if err != nil {
		return resetPaths{}, err
	}
	account, err := daemonLocation()
	if err != nil {
		return resetPaths{}, err
	}
	accountRoot := filepath.Dir(account)
	for _, path := range []*string{&root, &cache, &accountRoot, &account} {
		checked, err := validateResetDirectory(*path)
		if err != nil {
			return resetPaths{}, err
		}
		*path = checked
	}
	custom := os.Getenv("SSHO_HOME") != ""
	var legacy, legacyCache string
	if !custom {
		base, err := os.UserConfigDir()
		if err != nil {
			return resetPaths{}, err
		}
		oldRoot := filepath.Join(base, "ssho")
		if filepath.Clean(oldRoot) != filepath.Clean(root) {
			legacy, err = validateResetDirectory(oldRoot)
			if err != nil {
				return resetPaths{}, err
			}
		}
		oldCache, err := os.UserCacheDir()
		if err != nil {
			return resetPaths{}, err
		}
		if runtime.GOOS == "windows" {
			oldCache = filepath.Join(oldCache, "ssho", "releases")
		} else {
			oldCache = filepath.Join(oldCache, "ssho")
		}
		legacyCache, err = validateResetDirectory(oldCache)
		if err != nil {
			return resetPaths{}, err
		}
	}
	return resetPaths{
		state: root, cache: cache, account: account, legacy: legacy, legacyCache: legacyCache,
		customState: custom,
	}, nil
}

// clear runs with startup and owner locked.
func (p resetPaths) clear(locks ...*sys.FileLock) error {
	if _, err := prepareStateDir(p.state, ""); err != nil {
		return err
	}
	history, err := lockStateFile(filepath.Join(p.state, historyLock))
	if err != nil {
		return err
	}
	defer history.Close()
	locks = append(locks, history)
	// Keep lock inodes stable: a waiting client must never acquire a deleted lock
	// while another client starts a replacement daemon under a different inode.
	keep := make(map[string]bool)
	for _, lock := range locks {
		parent, err := filepath.EvalSymlinks(filepath.Dir(lock.Path()))
		if err != nil {
			return err
		}
		keep[filepath.Join(parent, filepath.Base(lock.Path()))] = true
	}
	if p.customState {
		// A custom state directory may contain user files; clear only ssho's
		// known entries and leave unrelated contents alone.
		for _, name := range []string{"identity", "shells", "shell-tree", "connections", "approvals", "requests", "mounts", "mount-history", "forwards", "peers", "names", "activity", "network-addresses.json"} {
			if err := removeResetEntry(filepath.Join(p.state, name), keep); err != nil {
				return err
			}
		}
		// Preserve custom state if the cache contains it. A dedicated cache
		// below the state directory can still be cleared normally.
		if resetContains(p.cache, p.state) {
			keep[p.state] = true
		}
	} else if err := removeResetData(p.state, keep); err != nil {
		return err
	}
	if p.cache != "" {
		if err := removeResetData(p.cache, keep); err != nil {
			return err
		}
	}
	if p.legacy != "" && filepath.Clean(p.legacy) != filepath.Clean(p.state) {
		if err := removeResetData(p.legacy, keep); err != nil {
			return err
		}
	}
	if p.legacyCache != "" && filepath.Clean(p.legacyCache) != filepath.Clean(p.cache) {
		if err := removeResetData(p.legacyCache, keep); err != nil {
			return err
		}
	}
	// The account directory has a fixed layout. Its other files and the
	// coordination lock files are outside reset's removal set.
	for _, name := range []string{"daemon.json", "local.log"} {
		if err := os.Remove(filepath.Join(p.account, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// State/cache roots must be dedicated directories, never a home directory,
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
	sameHome := resetContains(absolute, home) && resetContains(home, absolute)
	if absolute == filepath.Dir(absolute) || sameHome || resetContains(absolute, executable) {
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
	if homeInfo, err := os.Stat(home); err == nil && os.SameFile(info, homeInfo) {
		return "", fmt.Errorf("refusing to reset unsafe state directory: %s", path)
	}
	real, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", err
	}
	realExecutable, err := filepath.EvalSymlinks(executable)
	if err == nil && resetContains(real, realExecutable) || real == filepath.Dir(real) {
		return "", fmt.Errorf("refusing to reset unsafe state directory: %s", path)
	}
	return real, sys.EnsurePrivateStatePath(absolute, true)
}

func resetContains(parent, path string) bool {
	relative, err := filepath.Rel(parent, path)
	return err == nil && filepath.IsLocal(relative)
}

func removeResetData(root string, keep map[string]bool) error {
	for protected := range keep {
		if resetContains(protected, root) {
			return nil
		}
	}
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := removeResetEntry(filepath.Join(root, entry.Name()), keep); err != nil {
			return err
		}
	}
	// Empty roots have no remaining state; locked coordination directories stay.
	_ = os.Remove(root)
	return nil
}

func removeResetEntry(path string, keep map[string]bool) error {
	for protected := range keep {
		if sameResetEntry(protected, path) || resetContains(protected, path) {
			return nil
		}
	}
	for protected := range keep {
		if resetContains(path, protected) {
			return removeResetData(path, keep)
		}
	}
	return os.RemoveAll(path)
}

func sameResetEntry(a, b string) bool {
	aInfo, err := os.Lstat(a)
	if err != nil {
		return false
	}
	bInfo, err := os.Lstat(b)
	return err == nil && os.SameFile(aInfo, bInfo)
}

func checkDeploymentAdmission() error {
	dir, _ := deploymentCoordinates()
	if dir == "" {
		return nil
	}
	_, err := os.Lstat(filepath.Join(dir, deployment.ResetMarker))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("remote deployment reset is pending; retry kill HOST --all --reset")
}

func resetRemoteState(snapshot daemonSnapshot) error {
	dir, _ := deploymentCoordinates()
	if dir == "" {
		return fmt.Errorf("remote reset requires a deployed server")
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
	// Keep new tasks out until the client removes the executable after exit.
	if err := writeStateFile(filepath.Join(dir, deployment.ResetMarker), nil); err != nil {
		return err
	}
	paths := resetPaths{state: filepath.Join(dir, "state"), account: filepath.Dir(owner.Path())}
	return paths.clear(startup, owner)
}
