package termui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/archivefs"
	"github.com/jay-waves/sshore/internal/files/dirlist"
)

type lfArchive struct {
	name       string
	local      bool
	index      *archivefs.Archive
	err        error
	ready      chan struct{}
	previewDir string
}

func (a *lfArchive) displayPath(member string) string {
	if member == "." {
		member = ""
	}
	return a.name + "!/" + member
}

func (a *lfArchive) readDir(ctx context.Context, dir string) ([]dirlist.Entry, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-a.ready:
	}
	if a.err != nil {
		return nil, a.err
	}
	return a.index.ReadDir(dir)
}

func (a *lfArchive) preview(ctx context.Context, name string) error {
	m, err := a.index.Member(name)
	if err != nil {
		return err
	}
	base := path.Base(name)
	if err := files.ValidateName(base); err != nil {
		return err
	}
	if a.previewDir == "" {
		a.previewDir, err = os.MkdirTemp("", "sshore-lf-*")
		if err != nil {
			return err
		}
	}
	dir, err := os.MkdirTemp(a.previewDir, "open-*")
	if err != nil {
		return err
	}
	file := filepath.Join(dir, base)
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = m.Preview(f)
	err = errors.Join(err, f.Close())
	if err != nil {
		os.RemoveAll(dir)
		if errors.Is(err, archivefs.ErrPreviewLimit) {
			if a.local && strings.HasSuffix(strings.ToLower(a.name), ".zip") {
				fmt.Fprintln(os.Stderr, "File exceeds 128 MiB; opening the original ZIP.")
				return openLFPath(ctx, a.name)
			}
			return fmt.Errorf("%w; use a paired browser to copy this file", err)
		}
		return err
	}
	return openLFPath(ctx, file)
}

func (c *LocalConsole) browseArchive(ctx context.Context, outer LFOptions, name string) (BrowseSelection, error) {
	var selection BrowseSelection
	src, size, err := outer.OpenArchive(name)
	if err != nil {
		return selection, err
	}
	life, cancel := context.WithCancel(ctx)
	a := &lfArchive{name: name, local: outer.LocalFiles, ready: make(chan struct{})}
	go func() {
		defer close(a.ready)
		a.index, a.err = archivefs.Index(life, filepath.Base(name), src, size)
	}()
	closeArchive := func() {
		cancel()
		src.Close()
		<-a.ready
	}
	defer func() {
		if selection.CloseArchive == nil {
			closeArchive()
		}
		if a.previewDir != "" {
			os.RemoveAll(a.previewDir)
		}
	}()
	opts := LFOptions{
		Dir: ".", Title: outer.Title, Host: outer.Host, archive: a,
		ReadDir: a.readDir, Join: func(d, n string) string { return path.Join(d, n) }, Parent: path.Dir,
		browse: &selection, browseTransfers: outer.browseTransfers, console: c,
		Input: outer.Input, Output: outer.Output,
	}

	_, err = PickLF(ctx, opts)
	if err == nil && selection.Action == BrowseCopy {
		m, err := a.index.Member(selection.Path)
		if err != nil {
			return BrowseSelection{}, err
		}
		selection.ArchivePath = name
		selection.Member = &m
		selection.CloseArchive = closeArchive
	}
	return selection, err
}
