// Package pty owns child processes and their native pseudo-terminals.
package pty

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// ConfigureCommand applies platform-specific command-line rules.
func ConfigureCommand(cmd *exec.Cmd) { configureCommand(cmd) }

// Size is measured in character cells, excluding any client decorations.
type Size struct{ Cols, Rows uint16 }

func (s Size) validate() error {
	if s.Cols == 0 || s.Rows == 0 || s.Cols > 32767 || s.Rows > 32767 {
		return fmt.Errorf("terminal size must be between 1 and 32767")
	}
	return nil
}

// Config attaches a command to a native pseudo-terminal.
type Config struct {
	Cmd        *exec.Cmd
	Size       Size
	TaskCgroup string // Linux delegated cgroup v2 parent.
}

func (c Config) getenv(key string) string {
	if c.Cmd.Env == nil {
		return os.Getenv(key)
	}
	return envValue(c.Cmd.Env, key)
}

// Look up the shell using the launcher's environment and working directory.
// A bare name must not implicitly execute a file from a relative PATH entry.
func (c Config) executablePath() (string, error) {
	program := c.Cmd.Args[0]
	switch program {
	case "", ".", "..":
		return "", &exec.Error{Name: program, Err: exec.ErrNotFound}
	}
	if filepath.Base(program) != program {
		return c.findExecutable(program)
	}
	for _, dir := range filepath.SplitList(c.getenv("PATH")) {
		if runtime.GOOS == "windows" && dir == "" {
			continue
		}
		path, err := c.findExecutable(filepath.Join(dir, program))
		if err == nil {
			if !filepath.IsAbs(dir) {
				return "", &exec.Error{Name: program, Err: exec.ErrDot}
			}
			return path, nil
		}
	}
	return "", &exec.Error{Name: program, Err: exec.ErrNotFound}
}

func envValue(env []string, name string) string {
	for i := len(env) - 1; i >= 0; i-- {
		key, value, ok := strings.Cut(env[i], "=")
		if ok && (key == name || runtime.GOOS == "windows" && strings.EqualFold(key, name)) {
			return value
		}
	}
	return ""
}
