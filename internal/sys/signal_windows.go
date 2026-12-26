package sys

import "golang.org/x/sys/windows"

// Windows reports process exit codes without POSIX signal information.
func ExitSignal(error) (string, int) { return "", 0 }

// SignalJob terminates the entire job using shell-compatible exit codes.
func SignalJob(job windows.Handle, name string) error {
	switch name {
	case "TERM":
		return windows.TerminateJobObject(job, 143)
	case "KILL":
		return windows.TerminateJobObject(job, 137)
	default:
		return windows.ERROR_NOT_SUPPORTED
	}
}
