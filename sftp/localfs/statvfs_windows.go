package localfs

import (
	"context"
	"strings"

	"github.com/pkg/sftp/v2/encoding/ssh/filexfer/openssh"
	"golang.org/x/sys/windows"
)

// StatVFS returns volume capacity as reported for this Windows account.
func (h *ServerHandler) StatVFS(_ context.Context, req *openssh.StatVFSExtendedPacket) (*openssh.StatVFSExtendedReplyPacket, error) {
	name, err := h.toLocalPath(req.Path)
	if err != nil {
		return nil, err
	}
	native, err := windowsExtendedPath(name)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(native, `\\?\UNC\`) && !strings.HasSuffix(native, `\`) {
		native += `\`
	}
	path, err := windows.UTF16PtrFromString(native)
	if err != nil {
		return nil, err
	}
	stat := &openssh.StatVFSExtendedReplyPacket{BlockSize: 1, FragmentSize: 1, MaxNameLength: 255}
	if err := windows.GetDiskFreeSpaceEx(path, &stat.BlocksAvail, &stat.Blocks, &stat.BlocksFree); err != nil {
		return nil, err
	}
	// Volume-wide free bytes can exceed the total bytes allowed by the caller's quota.
	stat.BlocksFree = min(stat.BlocksFree, stat.Blocks)
	return stat, nil
}
