package mnt

import (
	"fmt"

	"golang.org/x/sys/windows"
)

func DefaultMountpoint(_, _ string, _ bool, _ func(string) error) (string, func(), error) {
	drives, err := windows.GetLogicalDrives()
	if err != nil {
		return "", nil, err
	}
	for letter := byte('Z'); letter >= 'D'; letter-- {
		if drives&(1<<uint(letter-'A')) == 0 {
			return string(letter) + ":", func() {}, nil
		}
	}
	return "", nil, fmt.Errorf("no free drive letter available for the mount")
}
