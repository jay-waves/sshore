package mountfs

import (
	"bufio"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"io"

	"github.com/jay-waves/sshore/internal/compression"
	"github.com/jay-waves/sshore/internal/ssh"
)

type Approval struct {
	Instance string `json:",omitempty"`
	Session  string
	PID      int
	ID       string
	Path     string
	ReadOnly bool
}

type message struct {
	Compression   string         `json:"compression,omitempty"`
	HomeDirectory string         `json:"home_directory,omitempty"`
	Account       string         `json:"account,omitempty"`
	Approval      *Approval      `json:"mount_approval,omitempty"`
	PeerMetadata  jsontext.Value `json:"peer_metadata,omitempty"`

	Type            string `json:"type"`
	SoftwareVersion string `json:"software_version,omitempty"`
	Error           string `json:"error,omitempty"`
	Directory       string `json:"directory,omitempty"`
	Name            string `json:"name,omitempty"`
}

const (
	// MaxDataLength is the largest data payload in one mount request.
	MaxDataLength   = 64 * 1024
	maxMountMessage = 64*1024 + 4096
)

type mountStream struct {
	io.ReadWriteCloser
	reader *bufio.Reader
}

func newMountStream(c io.ReadWriteCloser) *mountStream {
	return &mountStream{ReadWriteCloser: c, reader: bufio.NewReader(c)}
}

func (c *mountStream) Read(b []byte) (int, error) { return c.reader.Read(b) }
func writeMessage(w io.Writer, m message) error {
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return ssh.WriteControlFrame(w, body, maxMountMessage)
}

// OpenData opens the first stream and completes the mount handshake.
func OpenData(session *ssh.StreamMux, version string, approval *Approval, peer jsontext.Value, compress bool) (_ io.ReadWriteCloser, _ message, err error) {
	stream, err := session.OpenStream()
	if err != nil {
		return nil, message{}, err
	}
	defer func() {
		if err != nil {
			stream.Close()
		}
	}()
	data := newMountStream(stream)
	codec := compression.FileCodec(compress)
	if err := writeMessage(data, message{Type: "mount", Compression: codec, SoftwareVersion: version, Approval: approval, PeerMetadata: peer}); err != nil {
		return nil, message{}, err
	}
	ready, err := readMessage(data)
	if err != nil {
		return nil, message{}, err
	}
	if ready.SoftwareVersion != version {
		return nil, message{}, fmt.Errorf("mount version mismatch: client=%s, agent=%q", version, ready.SoftwareVersion)
	}
	if ready.Type != "mount_ready" {
		return nil, message{}, fmt.Errorf("remote mount agent: %s", ready.Error)
	}
	if ready.Compression != codec {
		return nil, message{}, fmt.Errorf("mount agent did not negotiate requested compression %q", codec)
	}
	return compression.Files(data, compress), ready, nil
}

func readMessage(r *mountStream) (message, error) {
	body, err := ssh.ReadControlFrame(r.reader, maxMountMessage)
	if err != nil {
		return message{}, err
	}
	var m message
	err = json.Unmarshal(body, &m)
	if err == nil && m.Type == "" {
		return m, fmt.Errorf("empty mount control type")
	}
	return m, err
}
