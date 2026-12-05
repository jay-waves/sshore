package main

import (
	"context"
	"fmt"

	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/termui"
)

type clientFileBrowser struct {
	instance, token string
	transport       *clientTransport
	position        termui.LFPosition
}

func (b *clientFileBrowser) browse(ctx context.Context, r *requestRecord) (result error) {
	defer func() {
		if cause := context.Cause(r.scope); cause != nil {
			result = fmt.Errorf("remote file browser disconnected: %w", cause)
		}
		if result != nil {
			*b = clientFileBrowser{}
		}
	}()
	token := r.Operations[0].Name
	if taskNumber(b.instance) != r.Connection.Instance || b.token != token || b.transport != r.transport {
		*b = clientFileBrowser{instance: r.Connection.Instance.String(), token: token, transport: r.transport}
	}
	local := termui.LocalFileSelection(r.Directory)
	local.OpenArchive = copyfs.OpenLocalRead
	local.Position = &b.position
	picked, err := browseHere(ctx, local)
	if err != nil {
		return err
	}
	if picked.SwitchHost {
		return nil
	}
	*b = clientFileBrowser{}
	if !validBrowserResult(picked.Path) {
		return fmt.Errorf("the selected directory cannot be printed as an absolute path")
	}
	r.selectedDir = picked.Path
	return nil
}
