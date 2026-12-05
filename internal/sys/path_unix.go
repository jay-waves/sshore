//go:build linux || (darwin && arm64)

package sys

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
)

// EnsurePrivateStatePath rejects an insecure Unix path.
func EnsurePrivateStatePath(path string, directory bool) error {
	return CheckPrivateStatePath(path, directory)
}

// CheckPrivateStatePath validates ownership, permissions and path type without following symlinks.
func CheckPrivateStatePath(path string, directory bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0077 != 0 || info.IsDir() != directory || (!directory && !info.Mode().IsRegular()) {
		return fmt.Errorf("state path must be owned by you, private, and not a symlink: %s", path)
	}
	return nil
}

func ValidateInstallTarget(target string) error {
	dirInfo, err := os.Stat(filepath.Dir(target))
	if err != nil {
		return err
	}
	owner, ok := dirInfo.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != uint32(os.Geteuid()) || dirInfo.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("automatic update requires a user-owned directory without group/world write access; install manually")
	}
	if info, e := os.Lstat(target); e == nil {
		owner, ok := info.Sys().(*syscall.Stat_t)
		if !ok || owner.Uid != uint32(os.Geteuid()) || !info.Mode().IsRegular() {
			return fmt.Errorf("automatic update requires a user-owned regular executable; install manually")
		}
	} else if !os.IsNotExist(e) {
		return e
	}
	return nil
}

func StatInstallTarget(path string) (os.FileInfo, error) { return os.Lstat(path) }

func IsInstallReplacementBlocked(error) bool { return false }

// OpenPath opens a path with the system default application.
func OpenPath(ctx context.Context, name string) error {
	name, err := filepath.Abs(name)
	if err != nil {
		return err
	}
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	cmd := exec.CommandContext(ctx, opener, name)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
