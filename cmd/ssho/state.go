package main

import (
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"

	"fmt"
	"os"

	"path/filepath"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/account"
	"github.com/jay-waves/sshore/internal/sys"
)

// writeStateJSON encodes metadata before replacing its private state file.
func writeStateJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writeStateFile(path, data)
}

// writeStateFile replaces metadata only after a complete private write. File transfers use
// no-overwrite publication instead.
func writeStateFile(path string, data []byte) error { return account.WriteFile(path, data) }

// Inside the daemon the state directory is already known.
func statePath(name string) (string, error) {
	if hub := accountActivity.Load(); hub != nil && hub.record.Directory != "" {
		return filepath.Join(hub.record.Directory, name), nil
	}
	root, _, err := accountState(time.Second)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, name), nil
}

// Resolve the state directory and live daemon from one ownership probe.
func accountState(wait time.Duration) (string, Daemon, error) {
	if daemon := accountActivity.Load(); daemon != nil {
		return daemon.record.Directory, daemon.record, nil
	}
	record, err := findDaemonWithin(wait)
	if err != nil && !os.IsNotExist(err) {
		return "", Daemon{}, err
	}
	root, err := configuredStateRoot(record)
	return root, record, err
}

func sshoHomePath() (string, error) { return account.Home() }

func configuredStateRoot(record Daemon) (string, error) {
	home, err := sshoHomePath()
	if err != nil {
		return "", err
	}
	root := filepath.Join(home, "state")
	explicit := os.Getenv("SSHO_HOME") != ""
	if record.UID == "" {
		return root, nil
	}
	if !filepath.IsAbs(record.Directory) {
		return "", fmt.Errorf("invalid account daemon state root")
	}
	if !explicit {
		return record.Directory, nil
	}
	same := filepath.Clean(root) == filepath.Clean(record.Directory)
	if !same {
		a, aErr := os.Stat(root)
		b, bErr := os.Stat(record.Directory)
		same = aErr == nil && bErr == nil && os.SameFile(a, b)
	}
	if !same {
		return "", fmt.Errorf("account daemon uses %s; SSHO_HOME cannot select another root while it is running", record.Directory)
	}
	return record.Directory, nil
}

// Dir resolves and prepares a private subdirectory under the configured state root.
func stateDir(name string) (string, error) {
	root, err := statePath("")
	if err != nil {
		return "", err
	}
	return prepareStateDir(root, name)
}

func prepareStateDir(root, name string) (string, error) { return account.PrepareDir(root, name) }

func openPrivateFileLock(path string) (*sys.FileLock, error) { return account.OpenLock(path) }

func tryPrivateFileLock(path string) (*sys.FileLock, error) {
	lock, err := openPrivateFileLock(path)
	if err != nil {
		return nil, err
	}
	if err := lock.TryLock(); err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

func openPrivateReadOnly(path string) (*os.File, error) {
	if err := sys.CheckPrivateStatePath(path, false); err != nil {
		return nil, err
	}
	return os.Open(path)
}

func lockStateFile(path string) (*sys.FileLock, error) { return account.Lock(path) }

func persistentMachineIdentity(reset bool) (string, error) {
	root, err := statePath("")
	if err != nil {
		return "", err
	}
	return account.MachineID(root, reset)
}

// Remember entry points locally; different routes are not proof of a clone.
func observeIdentityRoute(id, host string, ssh []string) (bool, error) {
	if !validMachineID(id) || host == "" {
		return false, nil
	}
	routeData, err := json.Marshal(struct {
		Host string
		SSH  []string
	}{host, ssh})
	if err != nil {
		return false, err
	}
	route := sha256.Sum256(routeData)
	var warn bool
	err = historyWrite("History.Identity", identityRoute{id, route}, &warn)
	return warn, err
}

// This identifier is advisory display metadata, never connection or account authority.
func localMachineIdentity() (string, string) {
	host, _ := os.Hostname()
	if host == "" {
		host = "local"
	}
	id, _ := persistentMachineIdentity(false)
	return id, host
}

func validMachineID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil && strings.ToLower(id) == id
}
