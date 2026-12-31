package main

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"time"

	"github.com/jay-waves/sshore/internal/term"
	xterm "golang.org/x/term"
)

func idleScreen(cols, rows int) string {
	const prompt = "Enter  New shell     Ctrl+C  Quit"
	return fmt.Sprintf("\x1b]0;ssho\a\x1b[?25l\x1b[2J\x1b[%d;%dH\x1b[1;36mssho\x1b[0m\x1b[%d;%dH%s",
		max(1, rows/2-1), max(1, (cols-4)/2+1), rows/2+1, max(1, (cols-len(prompt))/2+1), prompt)
}

func attach(c net.Conn, request *frame) error {
	workspaceAttach := request.Op == "resume" || request.Op == "attach" && request.ID == 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resize := make(chan term.ResizeEvent, 1)
	keys := make(chan []byte)
	var modes term.InputState
	var prediction *term.LinePrediction
	var output io.Writer
	var release func()
	acquire := func(flushInput bool) error {
		if request.redirected {
			output = os.Stdout
			if xterm.IsTerminal(int(os.Stdin.Fd())) {
				state, err := xterm.MakeRaw(int(os.Stdin.Fd()))
				if err != nil {
					return err
				}
				release = func() { xterm.Restore(int(os.Stdin.Fd()), state) }
			}
			return nil
		}
		restore, err := term.RawConsole()
		if err != nil {
			return err
		}
		if flushInput {
			if err = term.FlushInput(); err != nil {
				restore()
				return err
			}
		}
		input, stopInput := context.WithCancel(ctx)
		stop, err := term.StartShellKeyboard(input, func(b []byte, err error) {
			if input.Err() != nil {
				return
			}
			if err != nil {
				c.Close()
				return
			}
			select {
			case keys <- b:
			case <-input.Done():
			}
		}, resize)
		if err != nil {
			stopInput()
			restore()
			return err
		}
		var flush func() error
		output, flush = term.OutputWriter()
		release = func() {
			stopInput()
			stop()
			writeFull(output, prediction.Reset())
			flush()
			modes.RestoreScreen()
			restore()
			release = nil
		}
		return nil
	}
	if err := acquire(request.Op == "resume"); err != nil {
		return err
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	var turn uint64
	enc := gob.NewEncoder(c)
	send := func(f frame) error {
		f.Turn = turn
		c.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return enc.Encode(f)
	}
	size := func(op string) frame {
		w, h, err := xterm.GetSize(int(os.Stdout.Fd()))
		if err != nil || w <= 0 || h <= 0 {
			w, h = 80, 24
		}
		return frame{Op: op, Cols: w, Rows: h}
	}
	window := size(request.Op)
	window.TaskRef = request.TaskRef
	window.Remote = request.Remote
	window.FrontendID = request.FrontendID
	window.LaunchContext = request.LaunchContext
	var pulse <-chan time.Time
	if request.Remote {
		ticker := time.NewTicker(heartbeat)
		defer ticker.Stop()
		pulse = ticker.C
	}
	if err := send(window); err != nil {
		return err
	}
	incoming := make(chan frame)
	failed := make(chan error, 1)
	go func() {
		var reader io.Reader = c
		if request.Remote {
			reader = term.NewOutputReader(c)
		}
		dec := gob.NewDecoder(reader)
		for {
			var f frame
			if err := dec.Decode(&f); err != nil {
				failed <- err
				return
			}
			select {
			case incoming <- f:
			case <-ctx.Done():
				return
			}
		}
	}()
	var keysState term.Keys
	var current TaskRef
	var lastCode int
	confirmed := false
	var flushKeys <-chan time.Time
	var visit func() error
	var notice string
	park := func(open func() error) error {
		if visit != nil || current.ID == 0 {
			return nil
		}
		visit = open
		flushKeys = nil
		return send(frame{Op: "park", TaskRef: current})
	}
	input := func(events []term.KeyEvent) error {
		if prediction != nil {
			var data []byte
			if !keysState.InPaste() && len(events) == 1 && events[0].Action == term.KeyNone {
				data = prediction.Input(events[0].Data, time.Now())
			} else {
				data = prediction.Reset()
			}
			if err := writeFull(output, data); err != nil {
				return err
			}
		}
		for _, e := range events {
			f := frame{TaskRef: current, Data: e.Data}
			switch e.Action {
			case term.KeyLocal:
				return park(localVisit)
			case term.KeyHost:
				return park(chooseHost)
			case term.KeyNew:
				f.Op = "new"
			case term.KeyAttach:
				f.Op = "prev"
			case term.KeyDetach:
				f.Op = "detach"
				request.TaskRef = TaskRef{}
			case term.KeyRedraw:
				f.Op = "redraw"
			}
			if err := send(f); err != nil {
				return err
			}
		}
		return nil
	}
	var wake <-chan time.Time
	var resizeDue <-chan time.Time
	var deadline time.Time
	for {
		if next := prediction.Deadline(); next != deadline {
			deadline = next
			wake = nil
			if !next.IsZero() {
				wake = time.After(time.Until(next))
			}
		}
		select {
		case now := <-wake:
			if err := writeFull(output, prediction.Tick(now)); err != nil {
				return err
			}
		case <-pulse:
			if err := send(frame{Op: "pulse", Remote: true}); err != nil {
				return err
			}
		case err := <-failed:
			return err
		case <-resize:
			// ConPTY can repaint the entire screen for every intermediate size.
			// Keep processing input and output while the window is being dragged.
			var delay time.Duration
			if runtime.GOOS == "windows" {
				delay = 60 * time.Millisecond
			}
			resizeDue = time.After(delay)
		case <-resizeDue:
			resizeDue = nil
			next := size("resize")
			if next.Cols == window.Cols && next.Rows == window.Rows {
				continue
			}
			window = next
			if err := writeFull(output, prediction.Resize(window.Cols)); err != nil {
				return err
			}
			if err := send(window); err != nil {
				return err
			}
			if confirmed && current.ID == 0 {
				fmt.Print(idleScreen(window.Cols, window.Rows))
			}
		case <-flushKeys:
			flushKeys = nil
			if err := input(keysState.FlushPending()); err != nil {
				return err
			}
		case b := <-keys:
			if !confirmed || visit != nil {
				continue
			}
			if current.ID == 0 {
				var op string
				switch string(b) {
				case "\r", "\n", "\r\n":
					op = "new"
				case "\x03", "\x04":
					op = "detach"
				default:
					continue
				}
				if err := send(frame{Op: op}); err != nil {
					return err
				}
				continue
			}
			if request.redirected || request.noEscape {
				if err := send(frame{TaskRef: current, Data: b}); err != nil {
					return err
				}
				continue
			}
			if err := input(keysState.Feed(b)); err != nil {
				return err
			}
			if keysState.Pending() {
				flushKeys = time.After(40 * time.Millisecond)
			} else {
				flushKeys = nil
			}
		case f := <-incoming:
			switch f.Op {
			case "history":
				if r := request.route; r != nil && validMachineID(f.MachineID) {
					if warn, _ := observeIdentityRoute(f.MachineID, r.Host, r.SSH); warn {
						notice = "Same machine reached via another SSH route."
					}
					if err := historyWrite("History.Refresh", hostShells{*r, f.MachineID, f.Observed}, &struct{}{}); err != nil {
						notice = err.Error()
					}
				}
				continue
			case "visit":
				if !request.redirected && f.Visit != nil && f.TaskRef == current {
					if err := park(func() error { return f.Visit.follow(request.Remote) }); err != nil {
						return err
					}
				}
				continue
			case "cancel-visit":
				visit = nil
				continue
			case "parked":
				if visit == nil || current != f.TaskRef {
					return fmt.Errorf("unexpected navigation reply")
				}
				release()
				modes = term.InputState{}
				prediction = nil
				err := whileAway(visit, pulse, send, incoming, failed, &notice)
				visit = nil
				if err != nil {
					return err
				}
				if err := acquire(true); err != nil {
					return err
				}
				confirmed = false
				window = size("resize")
				if err := send(window); err != nil {
					return err
				}
				if err := send(frame{Op: "focus", TaskRef: current}); err != nil {
					return err
				}
				continue
			case "broken":
				request.returnOnIdle = false
				f.Op = "idle"
				fallthrough
			case "ready", "idle":

				if request.Op == "resume" && f.TaskRef != request.TaskRef {
					return fmt.Errorf("session changed during reconnect")
				}
				if request.redirected && !confirmed && f.Op == "ready" {
					go forwardInput(ctx, keys)
				}
				turn = f.Turn
				current = f.TaskRef
				confirmed = true
				request.TaskRef = TaskRef{}
				if f.Persistent {
					request.TaskRef = current
					request.Op = "ready"
				}
				keysState = term.Keys{HostKey: true, WindowKeys: true, LocalKey: request.Remote}
				flushKeys = nil
				if f.Op == "idle" {
					lastCode = f.Code
					if f.Failure != "" {
						fmt.Fprintln(os.Stderr, f.Failure)
					}
					if len(f.Data) > 0 && !request.redirected {
						fmt.Printf("Detached from shell/%s\r\n", f.Data)
					}
					if request.redirected || len(request.Command) > 0 || request.returnOnIdle || workspaceAttach && len(f.Data) > 0 {
						return status(lastCode, nil)
					}
				}
				if request.redirected {
					continue
				}
				modes.RestoreScreen()
				modes = term.InputState{}
				prediction = nil
				if request.Remote && !request.noEscape && f.Op == "ready" && !f.Program && os.Getenv("TERM") != "dumb" {
					prediction = term.NewLinePrediction(window.Cols, true)
				}
				term.ResetInputModes()
				if err := term.SyncMouse(&modes); err != nil {
					return err
				}
				if f.Op == "idle" {
					fmt.Print(idleScreen(window.Cols, window.Rows))
					continue
				}
				fmt.Print("\x1b[2J\x1b[H")

			case "pulse":
				continue
			case "shutdown":
				fmt.Print("\r\nNow in: calling terminal\r\n")
				return nil
			case "detached":
				if f.ID != 0 {
					fmt.Printf("\r\nDetached from shell/%08x\r\n", f.ID)
				}
				return status(lastCode, nil)
			case "error":
				if !confirmed {
					if request.Op == "resume" && string(f.Data) == errBusy.Error() {
						return errBusy
					}
					return fmt.Errorf("%s", f.Data)
				}
				fmt.Fprintln(os.Stderr, string(f.Data))
				continue
			}
			if !request.redirected {
				mouse := modes.MouseEnabled()
				modes.Observe(f.Data)
				f.Data = prediction.Output(f.Data, time.Now())
				if mouse != modes.MouseEnabled() {
					if err := term.SyncMouse(&modes); err != nil {
						return err
					}
				}
			}
			if !request.redirected && (f.Op == "ready" || bytes.Contains(f.Data, []byte("\x1b]0;"))) {
				f.Data = fmt.Appendf(f.Data, "\x1b]0;ssho: shell/%08x\a", current.ID)
			}
			if notice != "" && f.Op == "ready" {
				f.Data = fmt.Appendf(f.Data, "%s\r\n", notice)
				notice = ""
			}
			if _, err := output.Write(f.Data); err != nil {
				return err
			}
		}
	}
}

// PTYs have no stdin half-close. EOF ends input only, not output.
func forwardInput(ctx context.Context, keys chan<- []byte) {
	for {
		b := make([]byte, 32<<10)
		n, err := os.Stdin.Read(b)
		if n > 0 {
			select {
			case keys <- b[:n]:
			case <-ctx.Done():
				return
			}
		}
		if err != nil {
			return
		}
	}
}
