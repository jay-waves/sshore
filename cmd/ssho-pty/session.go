package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/jay-waves/sshore/internal/sys"
	"golang.org/x/crypto/ssh"
)

type launch struct {
	Config
	term, id, home, hosted       string
	args                         []string
	metadata, noLogin, noProfile bool
}

func (l *launch) setting(key, value string) bool {
	if strings.ContainsRune(value, 0) {
		return false
	}
	switch key {
	case "SSHO_ID":
		l.id = value
	case "SSHO_HOME":
		l.home = value
	case "SSHO_DIRECTORY":
		l.Dir = value
	case "SSHO_EXECUTABLE":
		l.hosted = value
	case "SSHO_ARG":
		l.args = append(l.args, value)
	case "SSHO_NO_LOGIN":
		l.noLogin = true
	case "SSHO_NO_PROFILE":
		l.noProfile = true
	case "SSHO_INFO":
		l.metadata = value == "1"
		return l.metadata
	default:
		return false
	}
	return true
}

type dimensions struct{ Cols, Rows, X, Y uint32 }

func (d dimensions) size() Size {
	if d.Cols > 32767 || d.Rows > 32767 || d.Rows == 0 || d.Cols == 0 {
		return Size{}
	}
	return Size{Cols: uint16(d.Cols), Rows: uint16(d.Rows)}
}

func serve(open ssh.NewChannel, l launch) {
	ch, requests, err := open.Accept()
	if err != nil {
		return
	}
	defer ch.Close()
	for r := range requests {
		ok := false
		switch r.Type {
		case "env":
			var e struct{ Key, Value string }
			ok = ssh.Unmarshal(r.Payload, &e) == nil && l.setting(e.Key, e.Value)
		case "pty-req":
			var p struct {
				Term             string
				Cols, Rows, X, Y uint32
				Modes            string
			}
			if l.Size.Cols == 0 && ssh.Unmarshal(r.Payload, &p) == nil && !strings.ContainsRune(p.Term, 0) {
				l.Size = dimensions{p.Cols, p.Rows, p.X, p.Y}.size()
				l.term, l.Modes = p.Term, p.Modes
				ok = l.Size.Cols != 0
			}
		case "window-change":
			var d dimensions
			if l.Size.Cols != 0 && ssh.Unmarshal(r.Payload, &d) == nil && d.size().Cols != 0 {
				l.Size = d.size()
				ok = true
			}
		case "exec", "shell":
			var cmd struct{ Text string }
			if l.Size.Cols == 0 || (r.Type == "exec" && (ssh.Unmarshal(r.Payload, &cmd) != nil || cmd.Text == "")) {
				break
			}
			if err := l.prepare(cmd.Text); err != nil {
				r.Reply(false, nil)
				return
			}
			child, err := Start(l.Config)
			if err != nil {
				r.Reply(false, nil)
				return
			}
			defer child.Close()
			if r.Reply(true, nil) != nil {
				return
			}
			l.run(ch, requests, child)
			return
		}
		r.Reply(ok, nil)
	}
}

func (l launch) report(ch ssh.Channel, t *Terminal) error {
	dir, fg := t.Inspect()
	data := fmt.Sprintf("%d\x00%s\x00%s\x00%s", t.PID(), t.Name(), dir, fg)
	if len(data) > 65535 {
		return io.ErrShortBuffer
	}
	_, err := ch.Stderr().Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(data))), data...))
	return err
}

func (l launch) run(ch ssh.Channel, requests <-chan *ssh.Request, t *Terminal) {
	if l.metadata && l.report(ch, t) != nil {
		return
	}
	done := t.pump(ch)
	for {
		select {
		case err := <-done:
			var status uint32
			if err != nil {
				var exit interface{ ExitCode() int }
				if errors.As(err, &exit) {
					status = uint32(exit.ExitCode())
				} else {
					status = 255
				}
				if signal, _ := sys.ExitSignal(err); signal != "" {
					ch.SendRequest("exit-signal", false, ssh.Marshal(struct {
						Name              string
						Core              bool
						Message, Language string
					}{signal, false, "", ""}))
					return
				}
			}
			ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
			return
		case r, ok := <-requests:
			if !ok {
				return
			}
			accepted := false
			switch r.Type {
			case "window-change":
				var d dimensions
				accepted = ssh.Unmarshal(r.Payload, &d) == nil && t.Resize(d.size()) == nil
			case "signal":
				var s struct{ Name string }
				if ssh.Unmarshal(r.Payload, &s) == nil {
					if l.metadata && s.Name == "INFO@sshore" {
						accepted = l.report(ch, t) == nil
					} else {
						accepted = t.Signal(s.Name) == nil
					}
				}
			}
			r.Reply(accepted, nil)
		}
	}
}

func (t *Terminal) pump(ch io.ReadWriter) <-chan error {
	go func() {
		if _, err := io.Copy(t, ch); err == nil {
			t.CloseWrite()
		}
	}()
	// A slow reader must not block input, signals or child reaping.
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(ch, t)
		if err != nil {
			t.Close()
			done <- err
			return
		}
		done <- t.Wait()
	}()
	return done
}
