package sftp

import (
	"context"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"

	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

// Both peers opt in before the server may send an unsolicited directory-change packet.
var directoryWatch = sshfx.ExtensionPair{Name: "directory-watch@jay-waves.github.io", Data: "1"}

// DirectoryWatcher supplies advisory invalidations for one server session.
// Changes runs alongside WatchDirectory. An empty notification resets all cached paths.
type DirectoryWatcher interface {
	WatchDirectory(dir, remove string) error
	Changes(ctx context.Context, notify func(string) error)
}

// WithDirectoryChanges offers the extension. The callback runs in receive order
// and must not wait for SFTP I/O on this connection.
func WithDirectoryChanges(changed func(string)) ClientOption {
	return func(cl *Client) error {
		cl.conn.changed = changed
		return nil
	}
}

func (cl *Client) SupportsDirectoryWatch() bool { return cl.conn.changed != nil }

func validWatchPath(s string) bool {
	return len(s) <= 4096 && strings.HasPrefix(s, "/") && !strings.ContainsRune(s, 0) && path.Clean(s) == s
}

// WatchDirectory replaces an optional prior subscription and acknowledges the new directory.
func (cl *Client) WatchDirectory(ctx context.Context, dir, remove string) error {
	if !cl.SupportsDirectoryWatch() {
		return sshfx.StatusOpUnsupported
	}
	if !validWatchPath(dir) || remove != "" && !validWatchPath(remove) {
		return sshfx.StatusBadMessage
	}
	data := sshfx.NewMarshalBuffer(8 + len(dir) + len(remove))
	data.AppendString(dir)
	data.AppendString(remove)
	return cl.sendPacket(ctx, ctx.Done(), &sshfx.ExtendedPacket{ExtendedRequest: directoryWatch.Name, Data: data})
}

func (srv *Server) watchDirectory(req *sshfx.ExtendedPacket) error {
	b, ok := req.Data.(*sshfx.Buffer)
	if !ok {
		return sshfx.StatusBadMessage
	}
	dir, remove := b.ConsumeString(), b.ConsumeString()
	if b.Err != nil || b.Len() != 0 || !validWatchPath(dir) || remove != "" && !validWatchPath(remove) {
		return sshfx.StatusBadMessage
	}
	return srv.DirectoryWatcher.WatchDirectory(dir, remove)
}

func (c *clientConn) directoryChanged(p *sshfx.RawPacket) error {
	dir := p.Data.ConsumeString()
	if c.changed == nil || p.RequestID != 0 || p.Data.Err != nil || p.Data.Len() != 0 || dir != "" && !validWatchPath(dir) {
		return fmt.Errorf("invalid SFTP directory notification")
	}
	c.changed(dir)
	return nil
}

// Serialize complete packets, including split DATA payloads, from both writers.
// Closing the carrier interrupts an event write before we join the watcher.
func (srv *Server) responseWriter(conn io.ReadWriteCloser) (func([]byte, []byte) error, func()) {
	write := func(header, payload []byte) error { return sshfx.WritePacketParts(conn, header, payload) }
	if !srv.watchEnabled {
		return write, func() { conn.Close() }
	}
	var mu sync.Mutex
	send := func(header, payload []byte) error {
		mu.Lock()
		defer mu.Unlock()
		return write(header, payload)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.DirectoryWatcher.Changes(ctx, func(dir string) error {
			data := sshfx.NewMarshalBuffer(13 + len(dir))
			data.StartPacket(sshfx.PacketTypeDirectoryChange, 0)
			data.AppendString(dir)
			header, payload, err := data.Packet(nil)
			if err == nil {
				err = send(header, payload)
			}
			if err != nil {
				conn.Close()
			}
			return err
		})
	}()
	return send, func() {
		cancel()
		conn.Close()
		<-done
	}
}
