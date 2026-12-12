package sftp

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"io"

	"github.com/jay-waves/sshore/internal/mnt"
	"github.com/jay-waves/sshore/internal/ssh"
)

type message struct {
	Compression   string         `json:"compression,omitempty"`
	HomeDirectory string         `json:"home_directory,omitempty"`
	Account       string         `json:"account,omitempty"`
	WindowsPaths  bool           `json:"windows_paths,omitempty"`
	ReadOnly      bool           `json:"read_only,omitzero"`
	PeerMetadata  jsontext.Value `json:"peer_metadata,omitempty"`

	Type  string `json:"type"`
	Error string `json:"error,omitempty"`
}

const maxMountMessage = 64*1024 + 4096

func writeMessage(w io.Writer, m message) error {
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return ssh.WriteControlFrame(w, body, maxMountMessage)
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
	var m message
	err = json.Unmarshal(body, &m)
	if err == nil && m.Type == "" {
		return m, fmt.Errorf("empty mount control type")
	}
	return m, err
}
