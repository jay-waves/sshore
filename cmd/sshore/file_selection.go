package main

import (
	"context"
	"errors"
	"io/fs"
	"path"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/termui"
)

type directoryPairReader func(ctx context.Context, dir, parent string) ([]files.DirEntry, error, []files.DirEntry, error)

func remoteFileSelection(dir, title, host string, directory bool, readDir func(context.Context, string) ([]files.DirEntry, error)) termui.LFOptions {
	return termui.LFOptions{
		Dir: dir, Title: title, Host: host, Directory: directory,
		Join: func(dir, name string) string { return path.Join(dir, name) }, Parent: path.Dir, ReadDir: readDir,
	}
}

func sftpFileSelection(dir, title, host string, directory bool, client *copyfs.Client) termui.LFOptions {
	picker := remoteFileSelection(dir, title, host, directory, func(ctx context.Context, name string) ([]files.DirEntry, error) {
		return files.DirEntriesWithModTimes(client.ReadDir(ctx, name))
	})
	picker.OpenArchive = client.OpenRead
	return picker
}

func pairedFileSelection(dir, title, host string, directory bool, read directoryPairReader) termui.LFOptions {
	picker := remoteFileSelection(dir, title, host, directory, func(ctx context.Context, dir string) ([]files.DirEntry, error) {
		entries, err, _, _ := read(ctx, dir, "")
		return entries, err
	})
	picker.ReadPair = read
	return picker
}

func listingEntries(entries []fs.DirEntry, err error) ([]files.DirEntry, string) {
	list, err := files.FromDirEntries(entries, err)
	if err != nil {
		return nil, err.Error()
	}
	return list, ""
}

func listingError(message string) error {
	if message == "" {
		return nil
	}
	return errors.New(message)
}
