//go:build linux || (darwin && arm64)

package mnt

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func DefaultMountpoint(name, remoteRoot string, windowsPaths bool, validate func(string) error) (string, func(), error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", nil, err
	}
	root := filepath.Join(home, "mnt")
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", nil, err
	}
	// ~/mnt may already be shared for other user-managed mounts (mode 0755).
	// Require ownership and prevent other users from replacing mount directories.
	info, err := os.Lstat(root)
	if err != nil {
		return "", nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || st.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0022 != 0 {
		return "", nil, fmt.Errorf("mount parent must be a directory owned by you and not writable by others: %s", root)
	}
	parts, err := mountDirectoryParts(name, remoteRoot, windowsPaths)
	if err != nil {
		return "", nil, err
	}
	baseInfo, err := os.Stat(root)
	if err != nil {
		return "", nil, err
	}
	baseStat, ok := baseInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return "", nil, fmt.Errorf("cannot inspect mount namespace %s", root)
	}
	parent := root
	for _, part := range parts[:len(parts)-1] {
		parent = filepath.Join(parent, part)
		parentInfo, err := os.Stat(filepath.Dir(parent))
		if err != nil {
			return "", nil, err
		}
		parentStat, ok := parentInfo.Sys().(*syscall.Stat_t)
		if !ok || parentStat.Dev != baseStat.Dev {
			return "", nil, fmt.Errorf("mountpoint %s is inside another mounted directory", filepath.Dir(parent))
		}
		if err := os.Mkdir(parent, 0700); err != nil && !os.IsExist(err) {
			return "", nil, err
		}
		info, err := os.Stat(parent)
		if err != nil {
			return "", nil, err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Dev != baseStat.Dev {
			return "", nil, fmt.Errorf("mountpoint %s is inside another mounted directory", parent)
		}
	}
	point := filepath.Join(parent, parts[len(parts)-1])
	if err := os.Mkdir(point, 0700); err != nil {
		if !os.IsExist(err) {
			return "", nil, err
		}
		if validate == nil {
			return "", nil, fmt.Errorf("mountpoint validator is required")
		}
		if err := validate(point); err != nil {
			return "", nil, fmt.Errorf("mountpoint %s is already occupied: %w", point, err)
		}
		return point, func() {}, nil
	}
	return point, func() { _ = os.Remove(point) }, nil
}
