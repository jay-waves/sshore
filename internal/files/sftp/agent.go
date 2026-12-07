package sftp

import (
	"encoding/json/jsontext"
	"fmt"
	"io"
	"runtime"

	"github.com/fsnotify/fsnotify"
	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/ipc"
	sftp "github.com/pkg/sftp/v2"
	"github.com/pkg/sftp/v2/localfs"
)

// Serve serves the same stream protocol on a direct exec channel or an
// approved resource route. The data handshake authorizes the entire carrier.
func Serve(conn io.ReadWriteCloser, version string, backwardCompatible bool, account, home string, approval *Approval, observe func(jsontext.Value) func()) error {
	return serveMount(conn, version, backwardCompatible, account, home, approval, observe, &localfs.ServerHandler{ReadOnly: approval != nil && approval.ReadOnly}, true)
}

func serveMount(conn io.ReadWriteCloser, version string, backwardCompatible bool, account, home string, approval *Approval, observe func(jsontext.Value) func(), handler sftp.ServerHandler, nativePaths bool) error {
	defer conn.Close()
	data := newMountStream(conn)
	request, err := readMessage(data)
	if err != nil {
		return err
	}
	if !ipc.CompatibleVersions(version, request.SoftwareVersion, backwardCompatible) {
		err = fmt.Errorf("mount versions are incompatible: agent=%s, client=%q", version, request.SoftwareVersion)
	} else if request.Compression != "" && request.Compression != files.SnappyFramed {
		err = fmt.Errorf("unsupported mount compression %q", request.Compression)
	} else if request.Type != "mount" {
		err = fmt.Errorf("invalid mount handshake")
	} else if (request.Approval == nil) != (approval == nil) || approval != nil && *request.Approval != *approval {
		err = fmt.Errorf("mount approval identity changed")
	}
	if err != nil {
		_ = writeMessage(data, message{Type: "error", SoftwareVersion: version, Error: err.Error()})
		return err
	}
	if observe != nil && len(request.PeerMetadata) > 0 {
		if cleanup := observe(request.PeerMetadata); cleanup != nil {
			defer cleanup()
		}
	}
	if err := writeMessage(data, message{Type: "mount_ready", Compression: request.Compression, SoftwareVersion: version,
		Account: account, HomeDirectory: home, WindowsPaths: nativePaths && runtime.GOOS == "windows"}); err != nil {
		return err
	}
	server := sftp.Server{
		Handler: handler, Debug: io.Discard,
		MaxDataLength: files.SFTPDataLength, EnableEndMarkers: true, EnableRealPathStat: true,
	}
	if nativePaths {
		if watcher, err := fsnotify.NewWatcher(); err == nil {
			defer watcher.Close()
			server.DirectoryWatcher = directoryWatcher{watcher}
		}
	}
	return server.Serve(files.SFTPStream(data, request.Compression != ""))
}
