package main

import (
	"context"
	"fmt"
	"os"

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
	if b.instance != r.Connection.Instance || b.token != token || b.transport != r.transport {
		*b = clientFileBrowser{}
		source := fmt.Sprintf("From %s / %s", cleanText(r.Connection.Host), cleanText(r.Connection.Session))
		allowed, err := termui.ConfirmLocal(ctx, source, "Allow browsing local files and returning the chosen directory to this shell? [y/N] ")
		if err != nil {
			return err
		}
		if !allowed {
			fmt.Fprintln(os.Stderr, "Local browsing declined")
			return nil
		}
		*b = clientFileBrowser{instance: r.Connection.Instance, token: token, transport: r.transport}
	}
	local := termui.LocalFileSelection(r.Directory)
	local.OpenArchive = copyfs.OpenLocalRead
	local.SearchContent = copyfs.SearchContent
	local.Position = &b.position
	var picked termui.BrowsedDirectory
	err := termui.RunLocalConsole(func(console *termui.LocalConsole) error {
		var err error
		picked, err = console.Browse(ctx, local, nil)
		return err
	})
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
