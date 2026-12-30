package main

import (
	"os"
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
	source := l.Env
	if source == nil {
		source = os.Environ()
	}
	l.Env = make([]string, 0, len(source)+3)
	for _, entry := range source {
		k, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(k) {
		case "SSHO", "SSHORE", "SSHO_ID", "SSHORE_ID", "SSHO_HOME", "SSHORE_HOME", "SSHO_STATE_DIR", "SSHORE_STATE_DIR", "SSHO_WORKER_KEYS":
			continue
		}
		if runtime.GOOS == "windows" {
			k = strings.ToUpper(k)
		}
		switch k {
		case "TERM", "SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY":
			continue
		}
		l.Env = append(l.Env, entry)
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
