//go:build !windows

package main

import "os/exec"

func configureShellCommand(*exec.Cmd) {}
