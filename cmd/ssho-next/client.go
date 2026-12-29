package main

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"net"
	"os"
	"slices"
	"time"

	"github.com/jay-waves/sshore/internal/term"
	xterm "golang.org/x/term"
)

func idleScreen(cols, rows int) string {
	const prompt = "Enter  New shell     Ctrl+C  Quit"
	return fmt.Sprintf("\x1b]0;ssho-next\a\x1b[?25l\x1b[2J\x1b[%d;%dH\x1b[1;36mssho\x1b[0m\x1b[%d;%dH%s",
		max(1, rows/2-1), max(1, (cols-4)/2+1), rows/2+1, max(1, (cols-len(prompt))/2+1), prompt)
}

// Only the frontend knows navigation order. Commit a switch on ready.
type navigation []int

func (n *navigation) visit(id int) {
	if i := slices.Index(*n, id); i >= 0 {
		*n = (*n)[:i+1]
	} else {
		*n = append(*n, id)
	}
}

func (n navigation) top() int {
	if len(n) == 0 {
		return 0
	}
	return n[len(n)-1]
}

func (n *navigation) pop() int {
	if len(*n) > 0 {
		*n = (*n)[:len(*n)-1]
	}
	return n.top()
}

func attach(c net.Conn, request *frame, stack *navigation) error {
	fileAttach := request.Op == "resume" || request.Op == "attach" && request.ID == 0
	restore, err := term.RawConsole()
	if err != nil {
		return err
	}
	defer restore()
	if request.Op == "resume" {
		if err := term.FlushInput(); err != nil {
			return err
		}
	}
	output, flush := term.OutputWriter()
	defer flush()
	ctx, cancel := context.WithCancel(context.Background())
	resize := make(chan term.ResizeEvent, 1)
	keys := make(chan []byte)
	stop, err := term.StartShellKeyboard(ctx, func(b []byte, err error) {
		if err != nil {
			c.Close()
			return
		}
		select {
		case keys <- b:
		case <-ctx.Done():
		}
	}, resize)
	if err != nil {
		cancel()
		return err
	}
	defer stop()
	defer cancel()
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
	window.ID = request.ID
	window.Remote = request.Remote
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
		dec := gob.NewDecoder(c)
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
	id := -1
	var flushKeys <-chan time.Time
	input := func(events []term.KeyEvent) error {
		for _, e := range events {
			f := frame{ID: id, Data: e.Data}
			switch e.Action {
			case term.KeyNew:
				f.Op = "new"
			case term.KeyAttach:
				f.Op = "prev"
				if len(*stack) > 1 {
					f.Source = (*stack)[len(*stack)-2]
				}
			case term.KeyDetach:
				f.Op = "detach"
				request.ID = 0
			case term.KeyConsole, term.KeyRedraw:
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
			if id == 0 {
				fmt.Print(idleScreen(window.Cols, window.Rows))
			}
		case <-flushKeys:
			flushKeys = nil
			if err := input(keysState.FlushPending()); err != nil {
				return err
			}
		case b := <-keys:
			if id < 0 {
				continue
			}
			if id == 0 {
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
			case "pulse":
				continue
			case "shutdown":
				fmt.Print("\r\nNow in: calling terminal\r\n")
				return nil
			case "ready", "idle", "skipped":
				if f.Op == "skipped" {
					fmt.Fprintf(os.Stderr, "Cannot return to %08x: %s\r\n", f.ID, f.Data)
					f = frame{Op: "idle"}
				}
				if request.Op == "resume" && f.ID != request.ID {
					return fmt.Errorf("session changed during reconnect")
				}
				id = f.ID
				request.ID = 0
				if f.Persistent {
					request.ID = id
					request.Op = "ready"
				}
				keysState = term.Keys{WindowKeys: true}
				flushKeys = nil
				term.ResetInputModes()
				if f.Op == "idle" {
					if len(f.Data) > 0 {
						fmt.Printf("Detached from :%s\r\n", f.Data)
					}
					if back := stack.pop(); back != 0 {
						id = -1
						if err := send(frame{Op: "return", ID: back}); err != nil {
							return err
						}
						continue
					}
					if fileAttach && len(f.Data) > 0 {
						return nil
					}
					fmt.Print(idleScreen(window.Cols, window.Rows))
					continue
				}
				stack.visit(id)
				fmt.Print("\x1b[2J\x1b[H")
			case "detached":
				if f.ID != 0 {
					fmt.Printf("\r\nDetached from :%08x\r\n", f.ID)
				}
				return nil
			case "error":
				if id < 0 {
					if request.Op == "resume" && string(f.Data) == errBusy.Error() {
						return errBusy
					}
					return fmt.Errorf("%s", f.Data)
				}
				fmt.Fprintln(os.Stderr, string(f.Data))
				continue
			}
			if f.Op == "ready" || bytes.Contains(f.Data, []byte("\x1b]0;")) {
				f.Data = fmt.Appendf(f.Data, "\x1b]0;ssho: :%08x\a", id)
			}
			if _, err := output.Write(f.Data); err != nil {
				return err
			}
		}
	}
}
