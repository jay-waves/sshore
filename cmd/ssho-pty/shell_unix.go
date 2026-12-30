//go:build linux || darwin

package main

import (
	"bufio"

	"flag"
	"os"

	"path/filepath"
	"strconv"
	"strings"

	"github.com/jay-waves/sshore/internal/sys"
)

func shellFlags(o *options) {
	flag.BoolVar(&o.defaults.noLogin, "no-login", false, "Skip login shell startup")
	flag.BoolVar(&o.defaults.noProfile, "no-profile", false, "Skip interactive startup files")
}
func (l *launch) loginShell() string {
	if shell := l.getenv("SHELL"); shell != "" {
		return shell
	}
	f, err := os.Open("/etc/passwd")
	if err == nil {
		defer f.Close()
		uid := strconv.Itoa(os.Geteuid())
		scan := bufio.NewScanner(f)
		for scan.Scan() {
			fields := strings.Split(scan.Text(), ":")
			if len(fields) == 7 && fields[2] == uid && fields[6] != "" {
				return fields[6]
			}
		}
	}
	return "/bin/sh"
}

func (l *launch) shell(command string) error {
	l.Program = l.loginShell()
	if command != "" {
		l.Args = []string{"-c", l.command(command, sys.QuotePOSIX)}
		return nil
	}
	name := filepath.Base(l.Program)
	if l.noProfile {
		switch name {
		case "bash":
			l.Args = []string{"--noprofile", "--norc"}
		case "zsh":
			l.Args = []string{"-f"}
		case "fish":
			l.Args = []string{"--no-config"}
		case "sh":
		default:
			return os.ErrInvalid
		}
	} else if !l.noLogin {
		switch name {
		case "sh", "bash", "zsh", "fish", "dash", "ash", "ksh":
			l.Args = []string{"-l"}
		default:
			return os.ErrInvalid
		}
	}
	l.Args = append(l.Args, "-i")
	return nil
}
