package main

import (
	"context"
	"io"
	"os"
	"path"
	"sync/atomic"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/termui"
)

func copyBrowseMember(ctx context.Context, peer browseLocation, selection termui.BrowseSelection, ssh []string) error {
	name := path.Base(selection.Path)
	if err := files.ValidateName(name); err != nil {
		return err
	}
	m := selection.Member
	source, err := m.Open()
	if err != nil {
		return err
	}
	defer source.Close()
	if peer.host == "origin" {
		size := m.Size
		if size < 0 {
			size, err = io.Copy(io.Discard, source)
			if err != nil {
				return err
			}
		}
		return requestOperations([]operation{{Kind: "download", Path: selection.ArchivePath, Member: selection.Path, Name: name, Size: size, LocalHint: peer.dir}})
	}
	if peer.host != "here" {
		return withRemoteFiles(ctx, peer.host, ssh, func(client *copyfs.Client, home string) error {
			target, err := files.ExpandRemoteHome(peer.dir, home)
			if err != nil {
				return err
			}
			directory, err := (copyOptions{}).destinationIsDir(target, client.Stat)
			if err != nil {
				return err
			}
			if directory {
				target = path.Join(target, name)
			}
			if err := files.ValidateName(path.Base(target)); err != nil {
				return err
			}
			if err := copyfs.CheckTarget(target, client.Lstat); err != nil {
				return err
			}
			return termui.RunProgress(os.Stderr, "Upload "+name, m.Size, func(progress *atomic.Int64) error {
				return client.UploadReader(source, target, m.Size, progress)
			})
		})
	}
	dest, err := sys.ExpandHome(peer.dir)
	if err != nil {
		return err
	}
	target, err := copyfs.DownloadDestination(dest, name)
	if err != nil {
		return err
	}
	err = termui.RunProgress(os.Stderr, "Extract "+name, m.Size, func(progress *atomic.Int64) error {
		return copyfs.SaveNew(ctx, target, copyfs.CountReads(source, progress), m.Size)
	})
	if err != nil {
		return err
	}
	termui.Log(os.Stderr, "", termui.Success, "Saved %s\n", cleanText(target))
	return nil
}
