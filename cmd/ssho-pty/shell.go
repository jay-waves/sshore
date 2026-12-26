package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/jay-waves/sshore/internal/sys"
)

func (l *launch) prepare(command string) error {
	if l.Dir != "" {
		base, err := os.Getwd()
		if err != nil {
			return err
		}
		l.Dir, err = sys.ResolveStartupDirectory(base, l.Dir)
		if err != nil {
			return err
		}
	}
	if l.hosted != "" && !filepath.IsAbs(l.hosted) {
		return os.ErrInvalid
	}
	for _, entry := range os.Environ() {
		k, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(k) {
		case "SSHO", "SSHORE", "SSHO_ID", "SSHORE_ID", "SSHO_HOME", "SSHORE_HOME", "SSHO_STATE_DIR", "SSHORE_STATE_DIR", "SSHO_WORKER_KEYS":
			continue
		}
		if runtime.GOOS == "windows" {
			k = strings.ToUpper(k)
		}
		switch k {
		case "TERM":
			continue
		case "SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY":
			if l.hosted == "" {
				continue
			}
		case "PATH":
			if l.hosted != "" {
				continue
			}
		}
		l.Env = append(l.Env, entry)
	}
	if l.hosted != "" {
		path := filepath.Dir(l.hosted)
		if old := os.Getenv("PATH"); old != "" {
			path += string(os.PathListSeparator) + old
		}
		l.Env = append(l.Env, "PATH="+path)
	}
	l.Env = append(l.Env, "TERM="+l.term)
	if l.id != "" {
		l.Env = append(l.Env, "SSHO_ID="+l.id)
	}
	if l.home != "" {
		l.Env = append(l.Env, "SSHO_HOME="+l.home)
	}
	return l.shell(command)
}

func (l launch) command(text string, quote func(string) string) string {
	var b strings.Builder
	b.WriteString(text)
	for _, arg := range l.args {
		b.WriteByte(' ')
		b.WriteString(quote(arg))
	}
	return b.String()
}
