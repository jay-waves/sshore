package files

import (
	"context"
	"path/filepath"

	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

func (h *mountSFTPHandler) RealPath(_ context.Context, req *sshfx.RealPathPacket) (string, error) {
	name := req.Path
	if name == "" {
		name = "."
	}
	resolved, err := filepath.EvalSymlinks(name)
	if err != nil {
		return "", err
	}
	return filepath.Abs(resolved)
}

func mountWatchPath(p string) (string, error) { return p, nil }
func mountWatchEvent(p string) string         { return p }
