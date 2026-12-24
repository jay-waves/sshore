// Package pty drives the native ssho-pty worker through inherited pipes.
package pty

import (
	"io"

	"github.com/jay-waves/sshore/internal/taskid"
)

type TaskID = taskid.TaskID

type Size struct{ Cols, Rows int }

type ProcessInfo struct {
	PID                          int
	Shell, Directory, Foreground string
}

type Launch struct {
	NoLogin, NoProfile bool
	// Managed worker settings. Environment applies to the local launcher.
	Environment                       []string
	Directory, Home, HostedExecutable string
	Cols, Rows                        int
	Command                           []string
	Worker, Term, KeyDir              string
	Started                           func(ProcessInfo)
	Output                            io.Writer
	Stderr                            io.Writer
}
