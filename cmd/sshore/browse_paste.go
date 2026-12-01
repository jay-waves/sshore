package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/termui"
)

func pasteBrowseItem(ctx context.Context, client *copyfs.Client, item termui.BrowseItem, side int, dir string) error {
	local, remote := copyFilesystems(client)
	sides := [2]copyFilesystem{local, remote}
	from, to := sides[item.Side], sides[side]
	name := from.base(item.Path)
	if item.Member != nil {
		name = path.Base(item.Path)
	}
	if err := files.ValidateName(name); err != nil {
		return err
	}
	dest := to.join(dir, name)
	if err := copyfs.CheckTarget(dest, to.lstat); err != nil {
		return err
	}
	save := func(source io.Reader, size int64, target string) error {
		return termui.RunProgress(os.Stderr, "Copy "+to.base(target), size, func(p *atomic.Int64) error {
			if side == 1 {
				return client.UploadReader(source, target, size, p)
			}
			return copyfs.SaveNew(ctx, target, copyfs.CountReads(source, p), size)
		})
	}
	open := copyfs.OpenLocalRead
	if item.Side == 1 {
		open = client.OpenRead
	}
	if item.Member != nil {
		r, err := item.Member.Open()
		if err != nil {
			return err
		}
		defer r.Close()
		return save(r, item.Member.Size, dest)
	}
	if item.Side != side {
		options := copyOptions{sources: []copyEndpoint{{path: item.Path}}, target: copyEndpoint{path: dir}, upload: side == 1}
		if item.IsDir {
			return executeRecursiveCopy(ctx, client, options, false)
		}
		return executeCopy(ctx, client, options)
	}
	sep := "/"
	if side == 0 {
		sep = string(filepath.Separator)
	}
	if item.IsDir && (dir == item.Path || strings.HasPrefix(dir, item.Path+sep)) {
		return fmt.Errorf("cannot copy a directory into itself")
	}
	// Snapshot the tree before creating its destination, also for loopback SSH.
	entries, err := from.plan(ctx, item.Path, dest, to, false)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.directory {
			if err := to.mkdir(entry.target, 0755); err != nil {
				return err
			}
			continue
		}
		source, size, err := open(entry.source)
		if err != nil {
			return err
		}
		writeErr := save(source, size, entry.target)
		if err := errors.Join(writeErr, source.Close()); err != nil {
			return err
		}
	}
	return nil
}
