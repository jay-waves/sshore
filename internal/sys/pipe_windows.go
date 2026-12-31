package sys

import (
	"crypto/rand"
	"os"

	"golang.org/x/sys/windows"
)

// PipeHandles returns a connected reader and writer. Exactly one end is
// overlapped: the Go side for ConPTY, the native side for worker RPC.
func PipeHandles(asyncRead bool) (windows.Handle, windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(`\\.\pipe\ssho-` + rand.Text())
	if err != nil {
		return 0, 0, err
	}
	readMode := uint32(windows.PIPE_ACCESS_INBOUND | windows.FILE_FLAG_FIRST_PIPE_INSTANCE)
	writeFlags := uint32(windows.SECURITY_SQOS_PRESENT | windows.SECURITY_IDENTIFICATION)
	if asyncRead {
		readMode |= windows.FILE_FLAG_OVERLAPPED
	} else {
		writeFlags |= windows.FILE_FLAG_OVERLAPPED
	}
	r, err := windows.CreateNamedPipe(name, readMode,
		windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 0, 64*1024, 0, nil)
	if err != nil {
		return 0, 0, err
	}
	// CreateFile connects to the single server instance before returning.
	w, err := windows.CreateFile(name, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, writeFlags, 0)
	if err != nil {
		_ = windows.CloseHandle(r)
		return 0, 0, err
	}
	return r, w, nil
}

// WorkerPipe returns the reader and writer in os.Pipe order.
func WorkerPipe(workerReads bool) (*os.File, *os.File, error) {
	r, w, err := PipeHandles(workerReads)
	if err != nil {
		return nil, nil, err
	}
	return os.NewFile(uintptr(r), "worker-read"), os.NewFile(uintptr(w), "worker-write"), nil
}
