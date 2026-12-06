package ipc

import (
	json "encoding/json/v2"
	"errors"
	"io"
	"time"

	"github.com/jay-waves/sshore/internal/ssh"
)

const (
	HeartbeatInterval = 20 * time.Second
	HeartbeatTimeout  = 75 * time.Second
)

const MaxControlMessage = 64*1024 + 4096

type ControlStream interface {
	io.ReadWriteCloser
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}

func WriteJSON(w io.Writer, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return ssh.WriteControlFrame(w, body, MaxControlMessage)
}

func ReadJSON(r io.Reader, target any, options ...json.Options) error {
	body, err := ssh.ReadControlFrame(r, MaxControlMessage)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, target, options...)
}

func WriteMessage(w io.Writer, message Message) error { return WriteJSON(w, message) }

func WriteStream(stream ControlStream, message Message) error {
	_ = stream.SetWriteDeadline(time.Now().Add(5 * time.Second))
	err := WriteMessage(stream, message)
	_ = stream.SetWriteDeadline(time.Time{})
	return err
}

func ReadMessage(r io.Reader) (Message, error) {
	var message Message
	if err := ReadJSON(r, &message); err != nil {
		return message, err
	}
	switch message.Type {
	case "", "input", "output", "chunk":
		return message, errors.New("invalid control type")
	}
	return message, nil
}
