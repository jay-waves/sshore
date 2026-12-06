package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/jay-waves/sshore/internal/shell"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/tmux"
)

func (s *shellTask) processConfig(directory string) tmux.ProcessConfig {
	source := s.environment
	if source == nil {
		source = os.Environ()
	}
	config := tmux.ProcessConfig{
		Directory: directory, TaskCgroup: s.registry.cgroup, SetupError: s.registry.cgroupErr,
		ReportDirectory: runtime.GOOS == "windows" && !s.Hosted,
	}
	home, err := sshoHomePath()
	if err != nil {
		config.SetupError = err
		return config
	}
	if s.Hosted {
		executable, _ := os.Executable()
		var sudoDir string
		if config.SetupError == nil && executable != "" {
			var err error
			sudoDir, err = prepareHostedSudo(executable)
			if err != nil {
				config.SetupError = fmt.Errorf("prepare sudo for managed shell: %w", err)
			}
		}
		config.Environment = shell.HostedEnvironment(source, s.Instance.String(), executable, sudoDir, home)
		config.FallbackShell = "/bin/bash"
	} else {
		config.Environment = shell.LocalEnvironment(source, s.Instance.String(), home)
		config.Environment = s.registry.withImportsLocked(config.Environment)
	}
	return config
}

// Called while daemonTasks.mu is held by newShell.
func (s *daemonTasks) withImportsLocked(source []string) []string {
	var additions []string
	var names []string
	for _, registered := range s.entries {
		task, ok := registered.(*daemonResourceTask)
		if !ok {
			continue
		}
		task.mu.Lock()
		record := task.record
		task.mu.Unlock()
		if record.Host == "" {
			continue
		}
		name := strings.ToUpper(record.Host)
		name = strings.Map(func(r rune) rune {
			if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
				return r
			}
			return '_'
		}, name)
		if name == "" {
			continue
		}
		if name[0] >= '0' && name[0] <= '9' {
			name = "_" + name
		}
		if record.Kind == "network" && record.HostIP != "" {
			key := name + "_IP"
			names = append(names, key)
			additions = append(additions, key+"="+record.HostIP)
			continue
		}
		if !record.ImportHome || record.Mountpoint == "" {
			continue
		}
		for _, suffix := range []string{"", "_HOME"} {
			key := name + suffix
			names = append(names, key)
			additions = append(additions, key+"="+record.Mountpoint)
		}
	}
	if len(names) == 0 {
		return source
	}
	env := make([]string, 0, len(source)+len(additions))
	for _, item := range source {
		key, _, _ := strings.Cut(item, "=")
		remove := false
		for _, name := range names {
			if strings.EqualFold(key, name) {
				remove = true
				break
			}
		}
		if !remove {
			env = append(env, item)
		}
	}
	return append(env, additions...)
}

// Sudo can replace PATH before resolving its command. Only the local
// listener query needs the deployment path passed directly to system sudo.
func prepareHostedSudo(executable string) (string, error) {
	root := deployedStateRoot()
	if runtime.GOOS != "linux" || root == "" {
		return "", nil
	}
	const sudo = "/usr/bin/sudo"
	if _, err := os.Stat(sudo); err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	dir, err := prepareStateDir(root, "shell-bin")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "sudo")
	script := `#!/bin/sh
if [ "${1-}" = ssho ] && [ "${2-}" = lp ]; then
    case $#:${3-} in
        2:|3:--udp)
            shift
            exec ` + sudo + ` -- ` + shell.QuotePOSIX(executable) + ` "$@"
            ;;
    esac
fi
exec ` + sudo + ` "$@"
`
	staged, err := sys.StageSiblingFile(path, ".sudo-*", func(f *os.File) error {
		if _, err := f.WriteString(script); err != nil {
			return err
		}
		return f.Chmod(0700)
	})
	if err != nil {
		return "", err
	}
	defer os.Remove(staged)
	return dir, os.Rename(staged, path)
}
