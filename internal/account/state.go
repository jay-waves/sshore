package account

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/jay-waves/sshore/internal/sys"
	"os"
	"os/user"
	"path/filepath"
	"time"
)

func WriteFile(path string, data []byte) error {
	staged, err := sys.StageSiblingFile(path, ".state-*", func(f *os.File) error {
		if err := sys.EnsurePrivateStatePath(f.Name(), false); err != nil {
			return err
		}
		_, err := f.Write(data)
		return err
	})
	if err != nil {
		return err
	}
	defer os.Remove(staged)
	return os.Rename(staged, path)
}
func Home() (string, error) {
	root := os.Getenv("SSHO_HOME")
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if os.Geteuid() == 0 {
			if sudoUser := os.Getenv("SUDO_USER"); sudoUser != "" {
				if account, lookupErr := user.Lookup(sudoUser); lookupErr == nil {
					home = account.HomeDir
				}
			}
		}
		root = filepath.Join(home, ".ssho")
	}
	return filepath.Abs(root)
}
func PrepareDir(root, name string) (string, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	if err := sys.EnsurePrivateStatePath(root, true); err != nil {
		return "", err
	}
	dir := filepath.Join(root, name)
	if dir == root {
		return root, nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	if err := sys.EnsurePrivateStatePath(dir, true); err != nil {
		return "", err
	}
	return dir, nil
}
func OpenLock(path string) (*sys.FileLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = sys.EnsurePrivateStatePath(path, false); err != nil {
		f.Close()
		return nil, err
	}
	return sys.NewFileLock(f), nil
}
func Lock(path string) (*sys.FileLock, error) {
	lock, err := OpenLock(path)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		err = lock.TryLock()
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, sys.ErrFileLockBusy) || time.Now().After(deadline) {
			lock.Close()
			return nil, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// MachineID is advisory account metadata, never an authentication credential.
func MachineID(root string, reset bool) (string, error) {
	dir, err := PrepareDir(root, "identity")
	if err != nil {
		return "", err
	}
	lock, err := Lock(filepath.Join(dir, "state.lock"))
	if err != nil {
		return "", err
	}
	defer lock.Close()
	path := filepath.Join(dir, "salt")
	salt, err := os.ReadFile(path)
	if reset || os.IsNotExist(err) {
		salt = make([]byte, 32)
		rand.Read(salt)
		if err = WriteFile(path, salt); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	if len(salt) != 32 {
		return "", fmt.Errorf("invalid identity salt; run ssho reset")
	}
	sum := md5.Sum(append(append([]byte("ssho\x00"+sys.MachineID()+"\x00"), salt...), '\x00'))
	return hex.EncodeToString(sum[:]), nil
}
