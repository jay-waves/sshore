package sftp

import (
	"encoding/binary"
	"encoding/json/jsontext"
	"fmt"
	"io"

	"github.com/jay-waves/sshore/internal/mnt"
	"github.com/jay-waves/sshore/internal/ssh"
)

type message struct {
	Compression   string
	HomeDirectory string
	Account       string
	WindowsPaths  bool
	ReadOnly      bool
	PeerMetadata  jsontext.Value
	Type          string
	Error         string
}

const maxMountMessage = 64*1024 + 4096

const mountProtocolVersion = 1

const (
	mountTypeRequest = 1
	mountTypeReady   = 2
	mountTypeError   = 3
)

const (
	mountCodecNone   = 0
	mountCodecSnappy = 1
)

func writeMessage(w io.Writer, m message) error {
	body, err := encodeMessage(m)
	if err != nil {
		return err
	}
	return ssh.WriteControlFrame(w, body, maxMountMessage)
}

func encodeMessage(m message) ([]byte, error) {
	var kind byte
	switch m.Type {
	case "mount":
		kind = mountTypeRequest
	case "mount_ready":
		kind = mountTypeReady
	case "error":
		kind = mountTypeError
	default:
		return nil, fmt.Errorf("invalid mount message type %q", m.Type)
	}
	var codec byte
	switch m.Compression {
	case "":
		codec = mountCodecNone
	case mnt.SnappyFramed:
		codec = mountCodecSnappy
	default:
		return nil, fmt.Errorf("unsupported mount compression %q", m.Compression)
	}
	flags := byte(0)
	if m.ReadOnly {
		flags |= 1
	}
	if m.WindowsPaths {
		flags |= 2
	}
	body := []byte{mountProtocolVersion, kind, flags, 0, codec}
	fields := [][]byte{[]byte(m.Account), []byte(m.HomeDirectory), []byte(m.PeerMetadata), []byte(m.Error)}
	for _, field := range fields {
		if len(field) > maxMountMessage || len(body)+4+len(field) > maxMountMessage {
			return nil, fmt.Errorf("mount control message too large")
		}
		var size [4]byte
		binary.BigEndian.PutUint32(size[:], uint32(len(field)))
		body = append(body, size[:]...)
		body = append(body, field...)
	}
	return body, nil
}

func decodeMessage(body []byte) (message, error) {
	if len(body) < 5 || body[0] != mountProtocolVersion || body[3] != 0 || body[4] > mountCodecSnappy {
		return message{}, fmt.Errorf("invalid mount control header")
	}
	m := message{ReadOnly: body[2]&1 != 0, WindowsPaths: body[2]&2 != 0}
	if body[2]&^byte(3) != 0 {
		return message{}, fmt.Errorf("invalid mount control flags")
	}
	switch body[1] {
	case mountTypeRequest:
		m.Type = "mount"
	case mountTypeReady:
		m.Type = "mount_ready"
	case mountTypeError:
		m.Type = "error"
	default:
		return message{}, fmt.Errorf("invalid mount control type %d", body[1])
	}
	if body[4] == mountCodecSnappy {
		m.Compression = mnt.SnappyFramed
	}
	var fields [4][]byte
	at := 5
	for i := range fields {
		if len(body)-at < 4 {
			return message{}, io.ErrUnexpectedEOF
		}
		size := binary.BigEndian.Uint32(body[at : at+4])
		at += 4
		if uint64(size) > uint64(len(body)-at) {
			return message{}, io.ErrUnexpectedEOF
		}
		fields[i] = body[at : at+int(size)]
		at += int(size)
	}
	if at != len(body) {
		return message{}, fmt.Errorf("trailing mount control data")
	}
	m.Account, m.HomeDirectory, m.PeerMetadata, m.Error = string(fields[0]), string(fields[1]), jsontext.Value(fields[2]), string(fields[3])
	return m, nil
}

// OpenData completes the SFTP-specific handshake. Release compatibility is
// checked by the enclosing SSH service or shell session.
func OpenData(stream io.ReadWriteCloser, readOnly bool, peer jsontext.Value, compress bool) (_ io.ReadWriteCloser, _ message, err error) {
	defer func() {
		if err != nil {
			stream.Close()
		}
	}()
	codec := mnt.FileCodec(compress)
	if err := writeMessage(stream, message{Type: "mount", Compression: codec, ReadOnly: readOnly, PeerMetadata: peer}); err != nil {
		return nil, message{}, err
	}
	ready, err := readMessage(stream)
	if err != nil {
		return nil, message{}, err
	}
	if ready.Type != "mount_ready" {
		return nil, message{}, fmt.Errorf("remote mount agent: %s", ready.Error)
	}
	if ready.Compression != codec {
		return nil, message{}, fmt.Errorf("mount agent did not negotiate requested compression %q", codec)
	}
	return mnt.SFTPStream(stream, compress), ready, nil
}

func readMessage(r io.Reader) (message, error) {
	body, err := ssh.ReadControlFrame(r, maxMountMessage)
	if err != nil {
		return message{}, err
	}
	return decodeMessage(body)
}
