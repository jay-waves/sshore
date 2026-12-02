package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/termui"
)

func browseAttachedFiles(ctx context.Context, r *requestRecord) error {
	err := termui.RunLocalConsole(func(console *termui.LocalConsole) error {
		op := r.Operations[0]
		request := approvedResourceRequest(r.Connection.Session, r.PID, r.ID, op)
		request.Compression = files.SnappyFramed
		c, err := openAttachedResource(ctx, *r, request)
		if err != nil {
			return err
		}
		return withCopyClient(ctx, files.SFTPStream(c, true), func(client *copyfs.Client) error {
			browseCtx, cancel := context.WithCancelCause(ctx)
			defer cancel(nil)
			go func() {
				_ = client.Wait()
				cancel(errors.New("remote file browser disconnected"))
			}()
			local := termui.LocalFileSelection(r.Directory)
			local.OpenArchive = copyfs.OpenLocalRead
			remote := sftpFileSelection(op.Path, r.Connection.Host, client)
			picked, err := console.Browse(browseCtx, local, &remote, func(ctx context.Context) (bool, error) {
				source := fmt.Sprintf("From %s / %s", cleanText(r.Connection.Host), cleanText(r.Connection.Session))
				return termui.ConfirmLocal(ctx, source, "Allow browsing local files and returning the chosen directory to this shell? [y/N] ")
			})
			if cause := context.Cause(browseCtx); errors.Is(err, context.Canceled) && cause != nil {
				return cause
			}
			if err != nil {
				return err
			}
			r.selectedDir, err = browserResultPath(picked, r.windowsPaths)
			return err
		})
	})
	if cause := context.Cause(r.scope); cause != nil {
		return fmt.Errorf("remote file browser disconnected: %w", cause)
	}
	if errors.Is(err, context.Canceled) && ctx.Err() == nil {
		return nil
	}
	return err
}
