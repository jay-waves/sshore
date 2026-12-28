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
	// The worker only uses pipes and sockets; the shell gets its own pseudoconsole.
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

func DetachAccountDaemon(cmd *exec.Cmd) {
	// CREATE_NO_WINDOW still allocates a console host. The daemon only uses pipes and sockets.
	// OpenSSH closes its session job on exit. Request breakaway only when
	// permitted: a restrictive job rejects CreateProcess with access denied.
	flags := uint32(windows.DETACHED_PROCESS)
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if windows.QueryInformationJobObject(0, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)), nil) == nil &&
		limits.BasicLimitInformation.LimitFlags&windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK != 0 {
		flags |= windows.CREATE_BREAKAWAY_FROM_JOB
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags}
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
