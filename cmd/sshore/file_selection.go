package main

import (
	"context"
	"errors"
	"io/fs"
	"path"

	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/files/dirlist"
	"github.com/jay-waves/sshore/internal/termui"
)

type directoryPairReader func(ctx context.Context, dir, parent string) ([]dirlist.Entry, error, []dirlist.Entry, error)

func remoteFileSelection(dir, title, host string, directory bool, readDir func(context.Context, string) ([]dirlist.Entry, error)) termui.LFOptions {
	return termui.LFOptions{
		Dir: dir, Title: title, Host: host, Directory: directory,
		Join: func(dir, name string) string { return path.Join(dir, name) }, Parent: path.Dir, ReadDir: readDir,
	}
}

func sftpFileSelection(dir, title, host string, directory bool, client *copyfs.Client) termui.LFOptions {
	picker := remoteFileSelection(dir, title, host, directory, func(ctx context.Context, name string) ([]dirlist.Entry, error) {
		return dirlist.FromDirEntries(client.ReadDir(ctx, name))
	})
	picker.OpenArchive = client.OpenArchive
	return picker
}

func pairedFileSelection(dir, title, host string, directory bool, read directoryPairReader) termui.LFOptions {
	picker := remoteFileSelection(dir, title, host, directory, func(ctx context.Context, dir string) ([]dirlist.Entry, error) {
		entries, err, _, _ := read(ctx, dir, "")
		return entries, err
	})
	picker.ReadPair = read
	return picker
}

func listingEntries(entries []fs.DirEntry, err error) ([]dirlist.Entry, string) {
	list, err := dirlist.FromDirEntries(entries, err)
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
