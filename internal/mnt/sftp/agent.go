package sftp

import (
	"encoding/json/jsontext"
	"fmt"
	"io"
	"runtime"

	"github.com/fsnotify/fsnotify"
	"github.com/jay-waves/sshore/internal/mnt"
	sftp "github.com/pkg/sftp/v2"
	"github.com/pkg/sftp/v2/localfs"
)

// Serve handles the mount protocol after the enclosing SSH service or shell
// session has checked protocol compatibility.
func Serve(conn io.ReadWriteCloser, account, home string, observe func(jsontext.Value) func()) error {
	return serveMount(conn, account, home, observe, func(readOnly bool) sftp.ServerHandler {
		return &localfs.ServerHandler{ReadOnly: readOnly}
	}, true)
}

func serveMount(conn io.ReadWriteCloser, account, home string, observe func(jsontext.Value) func(), handler func(bool) sftp.ServerHandler, nativePaths bool) error {
	defer conn.Close()
	request, err := readMessage(conn)
	if err != nil {
		return err
	}
	if request.Compression != "" && request.Compression != mnt.SnappyFramed {
		err = fmt.Errorf("unsupported mount compression %q", request.Compression)
	} else if request.Type != "mount" {
		err = fmt.Errorf("invalid mount handshake")
	}
	if err != nil {
		_ = writeMessage(conn, message{Type: "error", Error: err.Error()})
		return err
	}
	if observe != nil && len(request.PeerMetadata) > 0 {
		if cleanup := observe(request.PeerMetadata); cleanup != nil {
			defer cleanup()
		}
	}
	if err := writeMessage(conn, message{Type: "mount_ready", Compression: request.Compression,
		Account: account, HomeDirectory: home, WindowsPaths: nativePaths && runtime.GOOS == "windows"}); err != nil {
		return err
	}
	server := sftp.Server{
		Handler: handler(request.ReadOnly), Debug: io.Discard,
		MaxDataLength: mnt.SFTPDataLength, EnableEndMarkers: true, EnableRealPathStat: true, EnableOpenStat: true,
		ParallelReads: true,
	}
	if nativePaths {
		if watcher, err := fsnotify.NewWatcher(); err == nil {
			defer watcher.Close()
			server.DirectoryWatcher = directoryWatcher{watcher}
		}
	}
	return server.Serve(mnt.SFTPStream(conn, request.Compression != ""))
}
