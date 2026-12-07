package sftp

import (
	"bufio"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"io"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/ipc"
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
	WindowsPaths  bool           `json:"windows_paths,omitempty"`
	Approval      *Approval      `json:"mount_approval,omitempty"`
	PeerMetadata  jsontext.Value `json:"peer_metadata,omitempty"`

	Type            string `json:"type"`
	SoftwareVersion string `json:"software_version,omitempty"`
	Error           string `json:"error,omitempty"`
}

const maxMountMessage = 64*1024 + 4096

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

// OpenData completes the mount handshake.
func OpenData(stream io.ReadWriteCloser, version string, backwardCompatible bool, approval *Approval, peer jsontext.Value, compress bool) (_ io.ReadWriteCloser, _ message, err error) {
	defer func() {
		if err != nil {
			stream.Close()
		}
	}()
	data := newMountStream(stream)
	codec := files.FileCodec(compress)
	if err := writeMessage(data, message{Type: "mount", Compression: codec, SoftwareVersion: version, Approval: approval, PeerMetadata: peer}); err != nil {
		return nil, message{}, err
	}
	ready, err := readMessage(data)
	if err != nil {
		return nil, message{}, err
	}
	if !ipc.CompatibleVersions(version, ready.SoftwareVersion, backwardCompatible) {
		return nil, message{}, fmt.Errorf("mount versions are incompatible: client=%s, agent=%q", version, ready.SoftwareVersion)
	}
	if ready.Type != "mount_ready" {
		return nil, message{}, fmt.Errorf("remote mount agent: %s", ready.Error)
	}
	if ready.Compression != codec {
		return nil, message{}, fmt.Errorf("mount agent did not negotiate requested compression %q", codec)
	}
	return files.SFTPStream(data, compress), ready, nil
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
