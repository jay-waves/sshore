package main

import (
	"context"
	"io/fs"
	"path"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/termui"
)

func sftpFileSelection(dir, host string, client *copyfs.Client) termui.LFOptions {
	picker := termui.LFOptions{
		Dir: dir, Title: "Files", Host: host, Join: func(dir, name string) string { return path.Join(dir, name) }, Parent: path.Dir,
		ReadDir: func(ctx context.Context, name string) ([]files.DirEntry, error) {
			return files.DirEntriesWithModTimes(client.ReadDir(ctx, name, 0))
		},
	}
	picker.ReadAhead = func(ctx context.Context, name string, limit int) ([]files.DirEntry, error) {
		return files.ReadDirWithinLimit(func(count int) ([]fs.DirEntry, error) {
			return client.ReadDir(ctx, name, count)
		}, limit)
	}
	picker.OpenArchive = client.OpenRead
	return picker
}
