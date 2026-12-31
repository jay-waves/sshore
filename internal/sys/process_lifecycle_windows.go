package sys

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func ProtectDaemonHangups() func() { return func() {} }

func DetachWorker(cmd *exec.Cmd) {
	// Keep native workers and redirected commands in their inherited job.
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}

func InheritPipe(cmd *exec.Cmd, pipe *os.File) (uintptr, error) {
	h := windows.Handle(pipe.Fd())
	if err := windows.SetHandleInformation(h, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
		return 0, err
	}
	cmd.SysProcAttr.AdditionalInheritedHandles = append(cmd.SysProcAttr.AdditionalInheritedHandles, syscall.Handle(h))
	return uintptr(h), nil
}

// NewShellJob keeps ordinary descendants under task control. Only a child
// explicitly created with CREATE_BREAKAWAY_FROM_JOB can leave this job.
func NewShellJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE |
		windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// DetachConsole avoids a hidden conhost for processes that only use pipes and sockets.
func DetachConsole(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS}
}

// A restrictive host job rejects an explicit breakaway request with access denied.
func DetachAccountDaemon(cmd *exec.Cmd) {
	DetachConsole(cmd)
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if windows.QueryInformationJobObject(0, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)), nil) == nil &&
		limits.BasicLimitInformation.LimitFlags&windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK != 0 {
		cmd.SysProcAttr.CreationFlags |= windows.CREATE_BREAKAWAY_FROM_JOB
	}
}

// Retain a wait-only handle across authenticated shutdown. The owner lock can be
// released before Windows unloads the daemon's executable.
func WaitForDaemonShutdown(ctx context.Context, pid int, shutdown func() error) error {
	if pid == os.Getpid() {
		return shutdown()
	}
	if pid <= 0 {
		return fmt.Errorf("cannot wait for daemon exit: invalid daemon process ID")
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return fmt.Errorf("cannot wait for daemon exit: %w", err)
	}
	defer windows.CloseHandle(handle)
	if err := shutdown(); err != nil {
		return err
	}
	deadline, _ := ctx.Deadline()
	milliseconds := max(0, time.Until(deadline).Milliseconds())
	status, err := windows.WaitForSingleObject(handle, uint32(milliseconds))
	if err != nil {
		return fmt.Errorf("wait for daemon exit: %w", err)
	}
	if status != windows.WAIT_OBJECT_0 {
		return fmt.Errorf("daemon process did not exit before the shutdown deadline")
	}
	return nil
}

func ConfigureCmd(cmd *exec.Cmd, command string) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: "cmd.exe /D /S /C \"" + command + "\""}
}
