// Package pty owns child processes and their native pseudo-terminals.
package pty

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/jay-waves/sshore/internal/shell"
)

// Size is measured in character cells, excluding any client decorations.
type Size struct{ Cols, Rows uint16 }

func (s Size) validate() error {
	if s.Cols == 0 || s.Rows == 0 || s.Cols > 32767 || s.Rows > 32767 {
		return fmt.Errorf("terminal size must be between 1 and 32767")
	}
	return nil
}

// Config adds terminal settings to the shared process launch description.
type Config struct {
	shell.Process
	Size       Size
	TaskCgroup string // Linux delegated cgroup v2 parent.
}

func (c Config) getenv(key string) string {
	if c.Process.Env == nil {
		return os.Getenv(key)
	}
	return shell.EnvValue(c.Process.Env, key)
}

// Look up the shell using the launcher's environment and working directory.
// A bare name must not implicitly execute a file from a relative PATH entry.
func (c Config) executablePath() (string, error) {
	switch c.Process.Program {
	case "", ".", "..":
		return "", &exec.Error{Name: c.Process.Program, Err: exec.ErrNotFound}
	}
	if filepath.Base(c.Process.Program) != c.Process.Program {
		return c.findExecutable(c.Process.Program)
	}
	for _, dir := range filepath.SplitList(c.getenv("PATH")) {
		if runtime.GOOS == "windows" && dir == "" {
			continue
		}
		path, err := c.findExecutable(filepath.Join(dir, c.Process.Program))
		if err == nil {
			if !filepath.IsAbs(dir) {
				return "", &exec.Error{Name: c.Process.Program, Err: exec.ErrDot}
			}
			return path, nil
		}
	}
	return "", &exec.Error{Name: c.Process.Program, Err: exec.ErrNotFound}
}
