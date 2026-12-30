package main

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"io"
	"net"
	"os"

	"time"

	"github.com/jay-waves/sshore/internal/term"
	xterm "golang.org/x/term"
)

func idleScreen(cols, rows int) string {
	const prompt = "Enter  New shell     Ctrl+C  Quit"
	return fmt.Sprintf("\x1b]0;ssho-next\a\x1b[?25l\x1b[2J\x1b[%d;%dH\x1b[1;36mssho\x1b[0m\x1b[%d;%dH%s",
		max(1, rows/2-1), max(1, (cols-4)/2+1), rows/2+1, max(1, (cols-len(prompt))/2+1), prompt)
}

func attach(c net.Conn, request *frame) error {
	fileAttach := request.Op == "resume" || request.Op == "attach" && request.ID == 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resize := make(chan term.ResizeEvent, 1)
	keys := make(chan []byte)
	var output io.Writer
	var release func()
	acquire := func(flushInput bool) error {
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
		release = func() { stopInput(); stop(); flush(); restore(); release = nil }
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
	enc := gob.NewEncoder(c)
	send := func(f frame) error {
		c.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return enc.Encode(f)
	}
	size := func(op string) frame {
		w, h, _ := xterm.GetSize(int(os.Stdout.Fd()))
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
		for _, e := range events {
			f := frame{TaskRef: current, Data: e.Data}
			switch e.Action {
			case term.KeyLocal:
				return park(localVisit)
			case term.KeyConsole:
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
	for {
		select {
		case <-pulse:
			if err := send(frame{Op: "pulse", Remote: true}); err != nil {
				return err
			}
		case err := <-failed:
			return err
		case <-resize:
			window = size("resize")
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
			case "visit":
				if f.Visit != nil && f.TaskRef == current {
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
				current = f.TaskRef
				confirmed = true
				request.TaskRef = TaskRef{}
				if f.Persistent {
					request.TaskRef = current
					request.Op = "ready"
				}
				keysState = term.Keys{WindowKeys: true, LocalKey: request.Remote}
				flushKeys = nil
				term.ResetInputModes()
				if f.Op == "idle" {
					if len(f.Data) > 0 {
						fmt.Printf("Detached from shell/%s\r\n", f.Data)
					}
					if request.returnOnIdle || fileAttach && len(f.Data) > 0 {
						return nil
					}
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
				return nil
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
			if f.Op == "ready" || bytes.Contains(f.Data, []byte("\x1b]0;")) {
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
