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
	parts, err := mountDirectoryParts(name, remoteRoot, windowsPaths)
	if err != nil {
		return "", nil, err
	}
	for _, part := range parts {
		if err := ValidateName(part); err != nil {
			return "", nil, err
		}
	}
	root := filepath.Join(home, "mnt")
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", nil, err
	}
	if err := validateMountParent(root); err != nil {
		return "", nil, err
	}
	parent := root
	createdParents := make([]string, 0, len(parts)-1)
	keepParents := false
	defer func() {
		if !keepParents {
			for i := len(createdParents) - 1; i >= 0; i-- {
				_ = os.Remove(createdParents[i])
			}
		}
	}()
	for _, part := range parts[:len(parts)-1] {
		parent = filepath.Join(parent, part)
		if err := os.Mkdir(parent, 0700); err != nil {
			if !os.IsExist(err) {
				return "", nil, err
			}
			if err := validateMountParent(parent); err != nil {
				return "", nil, err
			}
		} else {
			createdParents = append(createdParents, parent)
		}
	}
	point := filepath.Join(parent, parts[len(parts)-1])
	if validate == nil {
		return "", nil, fmt.Errorf("mountpoint validator is required")
	}
	if err := validate(point); err != nil {
		return "", nil, fmt.Errorf("mountpoint %s is unavailable: %w", point, err)
	}
	keepParents = true
	return point, func() {
		for i := len(createdParents) - 1; i >= 0; i-- {
			if os.Remove(createdParents[i]) != nil {
				break
			}
		}
	}, nil
}

func validateMountParent(name string) error {
	info, err := os.Lstat(name)
	if err != nil {
		return err
	}
	attrs := info.Sys().(*syscall.Win32FileAttributeData)
	if !info.IsDir() || attrs.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("mount parent %s must be a local directory", name)
	}
	return nil
}
