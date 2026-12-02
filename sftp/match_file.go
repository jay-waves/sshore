package sftp

import (
	"context"
	"crypto/sha256"
	"fmt"

	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

var matchFileExtension = sshfx.ExtensionPair{Name: "match-sha256@jay-waves.github.io", Data: "1"}

// MatchSHA256 asks the endpoint to compare an ordinary file without disclosing
// its contents or digest to a client holding a directory write grant.
func (cl *Client) MatchSHA256(ctx context.Context, path string, digest [sha256.Size]byte) (bool, error) {
	if !cl.HasExtension(&matchFileExtension) {
		return false, sshfx.StatusOpUnsupported
	}
	data := sshfx.NewMarshalBuffer(8 + len(path) + len(digest))
	data.AppendString(path)
	data.AppendBytes(digest[:])
	reply, err := getPacket[*sshfx.ExtendedReplyPacket](ctx, nil, cl, &sshfx.ExtendedPacket{ExtendedRequest: matchFileExtension.Name, Data: data})
	if err != nil {
		return false, wrapPathError("match-sha256", path, err)
	}
	buf := reply.Data.(*sshfx.Buffer)
	match := buf.ConsumeUint8()
	if buf.Err != nil || buf.Len() != 0 || match > 1 {
		return false, fmt.Errorf("invalid match-sha256 reply")
	}
	return match == 1, nil
}

func (srv *Server) matchFile(ctx context.Context, req *sshfx.ExtendedPacket) (sshfx.Packet, error) {
	data, ok := req.Data.(*sshfx.Buffer)
	if !ok {
		return nil, sshfx.StatusBadMessage
	}
	path, digest := data.ConsumeString(), data.ConsumeBytes()
	if data.Err != nil || data.Len() != 0 || len(digest) != sha256.Size {
		return nil, sshfx.StatusBadMessage
	}
	match, err := srv.MatchSHA256(ctx, path, [sha256.Size]byte(digest))
	if err != nil {
		return nil, err
	}
	reply := sshfx.NewMarshalBuffer(1)
	if match {
		reply.AppendUint8(1)
	} else {
		reply.AppendUint8(0)
	}
	return &sshfx.ExtendedReplyPacket{Data: reply}, nil
}
