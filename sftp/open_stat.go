package sftp

import (
	"context"
	"fmt"
	"io/fs"

	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

// The request carries a path string. The extended reply carries a handle
// string followed by v3 ATTRS from that same open file.
var openStatExtension = sshfx.ExtensionPair{Name: "open-stat@jay-waves.github.io", Data: "1"}

// OpenWithStat opens name for reading and returns its handle's attributes.
// A server without open-stat receives the usual OPEN and FSTAT requests.
func (cl *Client) OpenWithStat(name string) (*File, fs.FileInfo, error) {
	if !cl.HasExtension(&openStatExtension) {
		f, err := cl.Open(name)
		if err != nil {
			return nil, nil, err
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, nil, err
		}
		return f, info, nil
	}

	unlock, err := cl.lockOpenSlot()
	if err != nil {
		return nil, nil, wrapPathError("open", name, err)
	}
	defer unlock()

	path := sshfx.NewMarshalBuffer(4 + len(name))
	path.AppendString(name)
	reply, err := getPacket[*sshfx.ExtendedReplyPacket](context.Background(), nil, cl, &sshfx.ExtendedPacket{
		ExtendedRequest: openStatExtension.Name, Data: path,
	})
	if err != nil {
		return nil, nil, wrapPathError("open", name, err)
	}
	data := reply.Data.(*sshfx.Buffer)
	handle := data.ConsumeString()
	if data.Err != nil {
		return nil, nil, wrapPathError("open", name, data.Err)
	}
	f, err := cl.openedFile(name, handle)
	if err != nil {
		return nil, nil, err
	}
	info := &sshfx.NameEntry{Filename: name}
	if err := info.Attrs.UnmarshalFrom(data); err != nil || data.Len() != 0 {
		_ = f.Close()
		if err == nil {
			err = fmt.Errorf("trailing open-stat attributes")
		}
		return nil, nil, wrapPathError("fstat", name, err)
	}
	return f, info, nil
}

// A custom OPEN or FSTAT handler must still see its ordinary request.
func (srv *Server) supportsOpenStat() bool {
	return srv.EnableOpenStat && srv.hijacks[sshfx.PacketTypeOpen] == nil && srv.hijacks[sshfx.PacketTypeFStat] == nil
}

func (srv *Server) openWithStat(ctx context.Context, req *sshfx.ExtendedPacket) (sshfx.Packet, error) {
	data, ok := req.Data.(*sshfx.Buffer)
	if !ok {
		return nil, sshfx.StatusBadMessage
	}
	name := data.ConsumeString()
	if data.Err != nil || data.Len() != 0 {
		return nil, sshfx.StatusBadMessage
	}
	file, err := srv.Handler.Open(ctx, &sshfx.OpenPacket{Filename: name, PFlags: sshfx.FlagRead})
	if err != nil {
		return nil, err
	}
	attrs, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	handle := file.Handle()
	if _, loaded := srv.handles.LoadOrStore(handle, file); loaded {
		_ = file.Close()
		return nil, sshfx.StatusFailure
	}
	reply := sshfx.NewMarshalBuffer(4 + len(handle) + attrs.MarshalSize())
	reply.AppendString(handle)
	attrs.MarshalInto(reply)
	return &sshfx.ExtendedReplyPacket{Data: reply}, nil
}
