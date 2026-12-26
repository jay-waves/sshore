package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"strings"

	"golang.org/x/crypto/ssh"
)

type sshChannel struct {
	ssh.Channel
	start    *ssh.Request
	requests <-chan *ssh.Request
	metadata bool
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

func (d dimensions) size() Size { return terminalSize(int(d.Cols), int(d.Rows)) }

func serveSSH(open ssh.NewChannel, l launch) {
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
			l.run(sshChannel{ch, r, requests, l.metadata}, cmd.Text)
			return
		}
		r.Reply(ok, nil)
	}
}

func (c sshChannel) started(err error) error { return c.start.Reply(err == nil, nil) }

func (c sshChannel) report(info processInfo) error {
	data := fmt.Sprintf("%d\x00%s\x00%s\x00%s", info.pid, info.shell, info.directory, info.foreground)
	if len(data) > 65535 {
		return io.ErrShortBuffer
	}
	_, err := c.Stderr().Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(data))), data...))
	return err
}

func (c sshChannel) receive() (request, error) {
	for r := range c.requests {
		var q request
		switch r.Type {
		case "window-change":
			var d dimensions
			if ssh.Unmarshal(r.Payload, &d) == nil {
				q.size = d.size()
			}
		case "signal":
			var payload struct{ Name string }
			if ssh.Unmarshal(r.Payload, &payload) == nil {
				q.signal = payload.Name
				q.inspect = c.metadata && q.signal == "INFO@sshore"
			}
		}
		if !q.inspect && q.signal == "" && q.size.Cols == 0 {
			r.Reply(false, nil)
			continue
		}
		q.reply = func(ok bool) { r.Reply(ok, nil) }
		return q, nil
	}
	return request{}, io.EOF
}

// SSH closes the channel when its request stream ends.
func (c sshChannel) interrupt() { c.Close() }
func (c sshChannel) exit(status exitStatus) {
	if status.signal != "" {
		c.SendRequest("exit-signal", false, ssh.Marshal(struct {
			Name              string
			Core              bool
			Message, Language string
		}{status.signal, false, "", ""}))
		return
	}
	c.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(status.code)}))
}
