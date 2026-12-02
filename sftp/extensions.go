package sftp

import (
	"context"
	"io"

	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

// Both peers must opt in before an optional true boolean may follow DATA or READDIR NAME.
const endMarkersExtension = "end-markers@jay-waves.github.io"

// WithEndMarkers offers to receive end markers on DATA and READDIR replies.
func WithEndMarkers() ClientOption {
	return func(cl *Client) error {
		cl.conn.endMarkers = true
		return nil
	}
}

func (srv *Server) negotiateExtensions(offered []*sshfx.ExtensionPair) (extensions []*sshfx.ExtensionPair) {
	if srv.MatchSHA256 != nil {
		extensions = append(extensions, &matchFileExtension)
	}
	if srv.supportsOpenStat() {
		extensions = append(extensions, &openStatExtension)
	}
	if srv.EnableRealPathStat {
		extensions = append(extensions, realPathStatExtensionPair())
	}
	for _, ext := range offered {
		switch {
		case srv.DirectoryWatcher != nil && *ext == directoryWatch && !srv.watchEnabled:
			srv.watchEnabled = true
		case srv.EnableEndMarkers && ext.Name == endMarkersExtension && ext.Data == "1" && !srv.endMarkers:
			srv.endMarkers = true
		default:
			continue
		}
		extensions = append(extensions, ext)
	}
	return extensions
}

func (d *Dir) getNames(ctx context.Context, closed <-chan struct{}) ([]*sshfx.NameEntry, error) {
	if d.endOfList {
		return nil, io.EOF
	}
	reply, err := getPacket[*sshfx.NamePacket](ctx, closed, d.cl, &d.req)
	if err != nil {
		return nil, err
	}
	d.endOfList = d.cl.conn.endMarkers && reply.EndOfList
	if d.endOfList && len(reply.Entries) == 0 {
		return nil, io.EOF
	}
	return reply.Entries, nil
}
