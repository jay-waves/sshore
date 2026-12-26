package main

import (
	"cmp"
	_ "embed"
	"os"
	"path/filepath"
	"strings"

	"github.com/jay-waves/sshore/internal/sys"
	"golang.org/x/sys/windows"
)

//go:embed pwsh_integration.ps1
var integration string

func exitSignal(error) string { return "" }
func quoteCmd(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"&|<>^()") {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}
func quotePS(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func (l *launch) shell(command string) error {
	l.Program = cmp.Or(os.Getenv("SHELL"), os.Getenv("COMSPEC"))
	if l.Program == "" {
		dir, err := windows.GetSystemDirectory()
		if err != nil {
			return err
		}
		l.Program = filepath.Join(dir, "cmd.exe")
	}
	name := strings.ToLower(filepath.Base(l.Program))
	name = strings.TrimSuffix(name, ".exe")
	switch name {
	case "cmd":
		if command != "" {
			l.CmdCommand = l.command(command, quoteCmd)
		} else if l.noProfile {
			l.Args = []string{"/D"}
		}
	case "pwsh", "powershell":
		if command != "" {
			l.Args = []string{"-NoProfile", "-EncodedCommand", sys.EncodePowerShell(l.command(command, quotePS) + "; exit $LASTEXITCODE")}
		} else if l.noProfile {
			l.Args = []string{"-NoProfile"}
		} else if name == "pwsh" {
			l.Args = []string{"-NoExit", "-EncodedCommand", sys.EncodePowerShell(integration)}
		}
	default:
		if command != "" {
			l.Args = []string{"-c", l.command(command, sys.QuotePOSIX)}
		} else if l.noProfile {
			return os.ErrInvalid
		}
	}
	return nil
}
