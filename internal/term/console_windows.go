package term

import (
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var getConsoleProcessList = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleProcessList")

func SameTerminal(pid int) bool {
	if pid <= 0 {
		return false
	}
	processes := make([]uint32, 16)
	for {
		count, _, _ := getConsoleProcessList.Call(uintptr(unsafe.Pointer(&processes[0])), uintptr(len(processes)))
		if count == 0 {
			return false
		}
		if count > uintptr(len(processes)) {
			processes = make([]uint32, count)
			continue
		}
		for _, process := range processes[:count] {
			if process == uint32(pid) {
				return true
			}
		}
		return false
	}
}

// Windows input uses UTF-16 console APIs; consoleInput decodes segmented UTF-16
// and preserves control keys such as Ctrl-Z. Manual CI runs exercise it with
// native Windows race tests,
// but full interactive Windows Terminal behavior still needs manual testing;
// cross-compilation alone does not validate console interaction. Native mouse
// capture starts disabled and follows remote mouse requests; disabling Quick
// Edit alone must not enable mouse reports in a plain remote shell.

func RawConsole() (func(), error) {
	in, out := windows.Handle(os.Stdin.Fd()), windows.Handle(os.Stdout.Fd())
	var oldIn, oldOut uint32
	if err := windows.GetConsoleMode(in, &oldIn); err != nil {
		return nil, err
	}
	if err := windows.GetConsoleMode(out, &oldOut); err != nil {
		return nil, err
	}
	restore := func() {
		ResetInputModes()
		_ = windows.SetConsoleMode(in, oldIn)
		_ = windows.SetConsoleMode(out, oldOut)
	}
	// Do not inherit native mouse capture. With Quick Edit off, ConPTY
	// advertises ENABLE_MOUSE_INPUT to the outer terminal as mouse reporting,
	// even when the remote shell never requested it (with or without a mux).
	// Enter raw mode in one operation so no transient raw+mouse mode is exposed.
	mode := (oldIn | windows.ENABLE_VIRTUAL_TERMINAL_INPUT | windows.ENABLE_EXTENDED_FLAGS) &^
		(windows.ENABLE_ECHO_INPUT | windows.ENABLE_PROCESSED_INPUT | windows.ENABLE_LINE_INPUT |
			windows.ENABLE_QUICK_EDIT_MODE | windows.ENABLE_MOUSE_INPUT)
	err := windows.SetConsoleMode(in, mode)
	if err == nil {
		err = windows.SetConsoleMode(out, oldOut|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING|windows.DISABLE_NEWLINE_AUTO_RETURN)
	}
	if err == nil {
		// Clear a mode inherited from an earlier nested console or client.
		_, err = os.Stdout.WriteString("\x1b[?9001l")
	}
	if err != nil {
		restore()
		return nil, fmt.Errorf("Windows VT-capable console required: %w", err)
	}
	return restore, nil
}

func OutputWriter() (io.Writer, func() error) {
	w := &consoleOutput{out: os.Stdout}
	return w, w.Flush
}

// Approval runs before RawConsole enables VT output. Temporarily enable it
// for cleanup on Windows Terminal/ConPTY and VT-capable Console Host.
func writeTerminalControl(f *os.File, sequence string) {
	h := windows.Handle(f.Fd())
	var old uint32
	if windows.GetConsoleMode(h, &old) != nil {
		return
	}
	if windows.SetConsoleMode(h, old|windows.ENABLE_PROCESSED_OUTPUT|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) != nil {
		return
	}
	defer windows.SetConsoleMode(h, old)
	_, _ = f.WriteString(sequence)
}

// ReadConsole consumes VT text, but ConPTY multiplexers also consult the native
// mouse flag. Keep that flag aligned with the remote application's requests.
func SyncMouse(state *InputState) error {
	in := windows.Handle(os.Stdin.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(in, &mode); err != nil {
		return err
	}
	desired := mode &^ windows.ENABLE_MOUSE_INPUT
	if state.MouseEnabled() {
		desired |= windows.ENABLE_MOUSE_INPUT
	}
	if desired == mode {
		return nil
	}
	return windows.SetConsoleMode(in, desired)
}

func FlushInput() error {
	return windows.FlushConsoleInputBuffer(windows.Handle(os.Stdin.Fd()))
}

var cancelSynchronousIO = windows.NewLazySystemDLL("kernel32.dll").NewProc("CancelSynchronousIo")

type ResizeEvent struct{}

var readConsoleInput = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReadConsoleInputW")

// INPUT_RECORD with the union laid out as KEY_EVENT_RECORD. VT input mode
// translates special keys to character sequences before they reach this queue.
type consoleRecord struct {
	kind                    uint16
	_                       uint16
	down                    int32
	repeat, key, scan, char uint16
	state                   uint32
}

func (r consoleRecord) hasText() bool {
	const (
		alt  = 0x12
		ctrl = 0xc
	)
	// Alt+numpad commits its character on Alt release. Ctrl+Space and Ctrl+2
	// produce a literal NUL, unlike a modifier with no associated character.
	if r.down == 0 {
		return r.key == alt && r.char != 0
	}
	return r.char != 0 || r.state&ctrl != 0 && (r.key == '2' || r.key == ' ')
}

// ReadConsole discards window events. Consume them alongside the keyboard
// records so that two readers never compete for the same console input.
func shellInputReader(handle, cancel windows.Handle, resize chan<- ResizeEvent) io.Reader {
	var records [128]consoleRecord
	var pending []consoleRecord
	return &consoleInput{readUnits: func(buf []uint16) (int, error) {
		const (
			keyEvent    = 1
			windowEvent = 4
		)
		n := 0
		for n == 0 {
			if len(pending) == 0 {
				// CoreHost serializes ConDrv requests. A pending ReadConsoleInput
				// would also block WriteConsole until the next keystroke.
				index, err := windows.WaitForMultipleObjects([]windows.Handle{cancel, handle}, false, windows.INFINITE)
				if err != nil {
					return 0, err
				}
				if index == windows.WAIT_OBJECT_0 {
					return 0, context.Canceled
				}
				var count uint32
				ok, _, err := readConsoleInput.Call(uintptr(handle), uintptr(unsafe.Pointer(&records[0])), uintptr(len(records)), uintptr(unsafe.Pointer(&count)))
				if ok == 0 {
					return 0, err
				}
				pending = records[:count]
			}
			for len(pending) > 0 && n < len(buf) {
				r := &pending[0]
				switch r.kind {
				case windowEvent:
					select {
					case resize <- ResizeEvent{}:
					default:
					}
				case keyEvent:
					if r.hasText() {
						for r.repeat > 0 && n < len(buf) {
							buf[n] = r.char
							n++
							r.repeat--
						}
						if r.repeat > 0 {
							return n, nil
						}
					}
				}
				pending = pending[1:]
			}
		}
		return n, nil
	}}
}

func StartShellKeyboard(parent context.Context, emit func([]byte, error), resize chan<- ResizeEvent) (func(), error) {
	return startKeyboard(parent, emit, resize)
}

// stop joins the pinned console reader before another session or SSH prompt can
// consume input. emit must not block after ctx is cancelled.
func StartKeyboard(parent context.Context, emit func([]byte, error)) (func(), error) {
	return startKeyboard(parent, emit, nil)
}

func startKeyboard(parent context.Context, emit func([]byte, error), resize chan<- ResizeEvent) (func(), error) {
	// Give each reader its own console input handle. Reusing stdin after a
	// canceled ReadConsole can consume the next owner's first key on ConPTY.
	name, err := windows.UTF16PtrFromString("CONIN$")
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return nil, err
	}
	if resize != nil {
		var mode uint32
		if err = windows.GetConsoleMode(handle, &mode); err == nil {
			err = windows.SetConsoleMode(handle, mode|windows.ENABLE_WINDOW_INPUT)
		}
		if err != nil {
			windows.CloseHandle(handle)
			return nil, err
		}
	}
	wake, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(handle)
		return nil, err
	}
	reader := shellInputReader(handle, wake, resize)
	closeHandles := func() {
		windows.CloseHandle(wake)
		windows.CloseHandle(handle)
	}
	stop, err := startTerminalKeyboardReader(parent, emit, reader, wake)
	if err != nil {
		closeHandles()
		return nil, err
	}
	return sync.OnceFunc(func() { stop(); closeHandles() }), nil
}

// startConsoleThread owns a synchronous I/O thread and its native handle.
func startConsoleThread(parent context.Context, wake windows.Handle, run func(context.Context)) (func(), error) {
	if err := cancelSynchronousIO.Find(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	ready := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		thread, err := windows.OpenThread(windows.THREAD_TERMINATE, false, windows.GetCurrentThreadId())
		if err != nil {
			ready <- err
			return
		}
		defer windows.CloseHandle(thread)
		finished := make(chan struct{})
		interrupt := sync.OnceFunc(func() {
			// Cancellation can race with entry into the native call.
			windows.SetEvent(wake)
			timer := time.NewTicker(10 * time.Millisecond)
			defer timer.Stop()
			for {
				select {
				case <-finished:
					return
				default:
				}
				cancelSynchronousIO.Call(uintptr(thread))
				select {
				case <-finished:
					return
				case <-timer.C:
				}
			}
		})
		stopInterrupt := context.AfterFunc(ctx, interrupt)
		defer func() {
			// Join cancellation before releasing the handle and unpinning.
			close(finished)
			if !stopInterrupt() {
				interrupt()
			}
			cancel()
		}()
		ready <- nil
		run(ctx)
	}()
	if err := <-ready; err != nil {
		cancel()
		<-done
		return nil, err
	}
	return func() { cancel(); <-done }, nil
}

func startTerminalKeyboardReader(parent context.Context, emit func([]byte, error), reader io.Reader, wake windows.Handle) (func(), error) {
	return startConsoleThread(parent, wake, func(ctx context.Context) {
		buf := make([]byte, 4096)
		defer clear(buf)
		for ctx.Err() == nil {
			n, err := reader.Read(buf)
			if ctx.Err() != nil {
				return
			}
			if n > 0 {
				emit(append([]byte(nil), buf[:n]...), nil)
			}
			if err != nil {
				emit(nil, err)
				return
			}
		}
	})
}
