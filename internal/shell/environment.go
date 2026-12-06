package shell

import (
	"cmp"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// EnvValue reads the last matching environment entry using the target platform's case rules.
func EnvValue(env []string, name string) string {
	for _, e := range slices.Backward(env) {
		key, value, ok := strings.Cut(e, "=")
		if ok && (key == name || runtime.GOOS == "windows" && strings.EqualFold(key, name)) {
			return value
		}
	}
	return ""
}

// DefaultPath selects the account shell, with platform and hosting defaults.
func DefaultPath(env []string, fallback string) string {
	shell := EnvValue(env, "SHELL")
	if runtime.GOOS == "windows" {
		return cmp.Or(shell, EnvValue(env, "COMSPEC"), "cmd.exe")
	}
	return cmp.Or(shell, fallback, "/bin/sh")
}

func LocalEnvironment(source []string, id, home string) []string {
	env := make([]string, 0, len(source)+2)
	for _, item := range source {
		key, _, _ := strings.Cut(item, "=")
		if IsManagedEnvironmentKey(key) {
			continue
		}
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		switch key {
		case "SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY", "TERM":
			continue
		}
		env = append(env, item)
	}
	return append(env, "SSHO_ID="+id, "SSHO_HOME="+home)
}

func HostedEnvironment(source []string, id, executable, sudoDir, home string) []string {
	env := make([]string, 0, len(source)+3)
	for _, item := range source {
		key, _, _ := strings.Cut(item, "=")
		if !IsManagedEnvironmentKey(key) {
			env = append(env, item)
		}
	}
	env = append(env, "SSHO_ID="+id, "SSHO_HOME="+home)
	if executable != "" {
		path := filepath.Dir(executable)
		if sudoDir != "" {
			path += string(os.PathListSeparator) + sudoDir
		}
		if inherited := EnvValue(source, "PATH"); inherited != "" {
			path += string(os.PathListSeparator) + inherited
		}
		env = append(env, "PATH="+path)
	}
	return env
}

func IsManagedEnvironmentKey(key string) bool {
	for _, managed := range []string{
		"SSHO", "SSHORE", "SSHO_ID", "SSHORE_ID", "SSHO_HOME", "SSHORE_HOME",
		"SSHO_STATE_DIR", "SSHORE_STATE_DIR",
	} {
		if strings.EqualFold(key, managed) {
			return true
		}
	}
	return false
}
