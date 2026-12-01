package copyfs

import (
	"context"

	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
	"github.com/pkg/sftp/v2/localfs"
)

func RenameLocal(old, new string) error {
	from, err := localfs.EncodePath(old)
	if err != nil {
		return err
	}
	to, err := localfs.EncodePath(new)
	if err != nil {
		return err
	}
	return (&localfs.ServerHandler{}).Rename(context.Background(), &sshfx.RenamePacket{OldPath: from, NewPath: to})
}
