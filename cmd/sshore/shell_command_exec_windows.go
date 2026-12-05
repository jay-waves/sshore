//go:build windows

package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

func configureShellCommand(cmd *exec.Cmd) {
	if !strings.EqualFold(filepath.Base(strings.ReplaceAll(cmd.Path, "\\", "/")), "cmd.exe") || len(cmd.Args) < 4 {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: "cmd.exe /D /S /C \"" + strings.Join(cmd.Args[3:], " ") + "\"",
	}
}
