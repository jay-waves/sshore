//go:build !windows

package shell

import "os/exec"

func ConfigureCommand(*exec.Cmd) {}
