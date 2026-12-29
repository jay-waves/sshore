package main

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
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

type keyboard struct {
	id     int
	prefix bool
}

func (k *keyboard) input(b []byte, send func(frame) error) error {
	if k.id == 0 {
		switch string(b) {
		case "\r", "\n", "\r\n":
			return send(frame{Op: "new"})
		case "\x03", "\x04":
			return send(frame{Op: "detach"})
		}
		return nil
	}
	for len(b) > 0 {
		if k.prefix {
			k.prefix = false
			switch b[0] {
			case 'n':
				return send(frame{Op: "new", ID: k.id})
			case 'p':
				return send(frame{Op: "prev", ID: k.id})
			case 'd':
				return send(frame{Op: "detach"})
			}
			if err := send(frame{ID: k.id, Data: b[:1]}); err != nil {
				return err
			}
			b = b[1:]
			continue
		}
		data, rest, found := bytes.Cut(b, []byte{2})
		if len(data) > 0 {
			if err := send(frame{Data: data, ID: k.id}); err != nil {
				return err
			}
		}
		k.prefix = found
		b = rest
	}
	return nil
}

func attach(c net.Conn) error {
	restore, err := term.RawConsole()
	if err != nil {
		return err
	}
	defer restore()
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
	window := size("attach")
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
	kb := keyboard{id: -1}
	for {
		select {
		case err := <-failed:
			return err
		case <-resize:
			window = size("resize")
			if err := send(window); err != nil {
				return err
			}
			if kb.id == 0 {
				fmt.Print(idleScreen(window.Cols, window.Rows))
			}
		case b := <-keys:
			if kb.id < 0 {
				continue
			}
			if err := kb.input(b, send); err != nil {
				return err
			}
		case f := <-incoming:
			switch f.Op {
			case "ready", "idle":
				kb = keyboard{id: f.ID}
				term.ResetInputModes()
				if f.Op == "idle" {
					fmt.Print(idleScreen(window.Cols, window.Rows))
					continue
				}
				fmt.Printf("\x1b[2J\x1b[H\x1b]0;ssho-next %d\a", f.ID)
			case "detached":
				return nil
			case "error":
				fmt.Fprintln(os.Stderr, string(f.Data))
				continue
			}
			if _, err := os.Stdout.Write(f.Data); err != nil {
				return err
			}
		}
	}
}
