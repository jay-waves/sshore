package sftp

import (
	"context"
	"fmt"
	"io/fs"

	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

const realPathStatExtension = "realpath-stat@jay-waves.github.io"

func realPathStatExtensionPair() *sshfx.ExtensionPair {
	return &sshfx.ExtensionPair{Name: realPathStatExtension, Data: "1"}
}

// RealPathWithStat returns the canonical path and its attributes. It uses one
// request when the server advertises the extension, otherwise RealPath and Stat.
func (cl *Client) RealPathWithStat(name string) (string, fs.FileInfo, error) {
	if !cl.HasExtension(realPathStatExtensionPair()) {
		resolved, err := cl.RealPath(name)
		if err != nil {
			return "", nil, err
		}
		info, err := cl.Stat(resolved)
		return resolved, info, err
	}

	data := sshfx.NewMarshalBuffer(4 + len(name))
	data.AppendString(name)
	reply, err := getPacket[*sshfx.NamePacket](context.Background(), nil, cl, &sshfx.ExtendedPacket{
		ExtendedRequest: realPathStatExtension,
		Data:            data,
	})
	if err != nil {
		return "", nil, wrapPathError("realpath-stat", name, err)
	}
	if len(reply.Entries) != 1 || reply.Entries[0].Filename == "" || !reply.Entries[0].Attrs.HasPermissions() {
		return "", nil, wrapPathError("realpath-stat", name, fmt.Errorf("invalid path or missing type attributes"))
	}
	entry := reply.Entries[0]
	return entry.Filename, entry, nil
}

func (srv *Server) realPathWithStat(ctx context.Context, req *sshfx.ExtendedPacket) (sshfx.Packet, error) {
	data, ok := req.Data.(*sshfx.Buffer)
	if !ok {
		return nil, &sshfx.StatusPacket{StatusCode: sshfx.StatusBadMessage}
	}
	name := data.ConsumeString()
	if data.Err != nil || data.Len() != 0 {
		return nil, &sshfx.StatusPacket{StatusCode: sshfx.StatusBadMessage}
	}

	resolved, err := srv.Handler.RealPath(ctx, &sshfx.RealPathPacket{Path: name})
	if err != nil {
		return nil, err
	}
	attrs, err := srv.Handler.Stat(ctx, &sshfx.StatPacket{Path: resolved})
	if err != nil {
		return nil, err
	}
	return &sshfx.NamePacket{Entries: []*sshfx.NameEntry{{Filename: resolved, Attrs: *attrs}}}, nil
}
