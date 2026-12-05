package main

import (
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	deployment "github.com/jay-waves/sshore/internal/release/remote"
	"github.com/jay-waves/sshore/internal/sys"
	bolt "go.etcd.io/bbolt"
)

const maxDeploymentRecordBytes = 1 << 20

type deploymentEndpoint struct {
	Host, Home    string
	Destination   deploymentDestination
	CheckedClient string `json:",omitempty"`
}

// Deployment records are account-scoped across releases and state directories.
func deploymentHistoryTransaction(write bool, run func(*bolt.Tx) error) error {
	account, err := user.Current()
	if err != nil {
		return err
	}
	return stateDBTransaction(filepath.Join(account.HomeDir, ".sshore"), "history.db", write, run)
}

type deploymentDestination struct {
	User, Host, Port string
}

func (e deploymentEndpoint) cached() (entry deploymentEndpoint, err error) {
	key, err := json.Marshal(e.Destination)
	if err != nil {
		return entry, err
	}
	err = deploymentHistoryTransaction(false, func(tx *bolt.Tx) error {
		_, err := readBucketJSON(tx.Bucket([]byte(version)), key, &entry)
		return err
	})
	return entry, err
}

func (e deploymentEndpoint) remember(home, clientID string) error {
	key, err := json.Marshal(e.Destination)
	if err != nil {
		return err
	}
	return deploymentHistoryTransaction(true, func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(version))
		if err != nil {
			return err
		}
		e.Home, e.CheckedClient = home, clientID
		data, err := marshalBoundedStateJSON("deployment endpoint", e, maxDeploymentRecordBytes)
		if err != nil {
			return err
		}
		return bucket.Put(key, data)
	})
}

var deploymentReleaseBase = "https://github.com/jay-waves/sshore/releases/download"

// The binary's startup location selects state for service, daemon and CLI.
var deploymentCoordinates = sync.OnceValues(func() (directory, clientID string) {
	exe, err := os.Executable()
	if err != nil {
		return "", ""
	}
	dir := filepath.Dir(exe)
	parent := filepath.Dir(dir)
	id := filepath.Base(parent)
	if filepath.Base(dir) != version || !validMachineID(id) {
		return "", ""
	}
	account, err := user.Current()
	if err != nil {
		return "", ""
	}
	root := filepath.Join(account.HomeDir, filepath.FromSlash(deployment.ClientDirectory))
	if !sameDeploymentRoot(filepath.Dir(parent), root) {
		home, err := filepath.EvalSymlinks(account.HomeDir)
		if err != nil || !sameDeploymentRoot(filepath.Dir(parent), filepath.Join(home, filepath.FromSlash(deployment.ClientDirectory))) {
			return "", ""
		}
	}
	return dir, id
})

func sameDeploymentRoot(path, root string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(path, root)
	}
	return path == root
}

func deployedStateRoot() string {
	if dir, _ := deploymentCoordinates(); dir != "" {
		return filepath.Join(dir, "state")
	}
	return ""
}

func deploymentClientID() (string, error) {
	if _, id := deploymentCoordinates(); id != "" {
		return id, nil
	}
	daemon, err := daemonLocation()
	if err != nil {
		return "", err
	}
	root := filepath.Dir(daemon)
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	if err := sys.EnsurePrivateStatePath(root, true); err != nil {
		return "", err
	}
	lock, err := lockStateFile(filepath.Join(root, "deployment-id.lock"))
	if err != nil {
		return "", err
	}
	defer lock.Close()
	name := filepath.Join(root, "deployment-id")
	id, err := os.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		value := resourceToken()[:32]
		return value, writeStateFile(name, []byte(value))
	}
	if err != nil {
		return "", err
	}
	if !validMachineID(string(id)) {
		return "", fmt.Errorf("invalid deployment ID in %s", name)
	}
	return string(id), nil
}
