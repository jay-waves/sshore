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
	name        string
	local       bool
	index       *archivefs.Archive
	err         error
	ready       chan struct{}
	previewDir  string
	refs        int
	closeSource func()
}

// The view and each marked member hold a reference. Leaving the archive can
// release the view while a later paste still reads the originally opened file.
func (a *lfArchive) release() {
	a.refs--
	if a.refs == 0 {
		a.closeSource()
	}
}
func (o LFOptions) displayPath(member string) string {
	if o.archive == nil {
		return member
	}
	if member == "." {
		member = ""
	}
	return o.archive.name + "!/" + member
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
			return fmt.Errorf("%w; mark the file and paste it into a directory", err)
		}
		return err
	}
	return openLFPath(ctx, file)
}

func openLFArchive(ctx context.Context, outer LFOptions, name string) (LFOptions, func(), error) {
	src, size, err := outer.OpenArchive(name)
	if err != nil {
		return LFOptions{}, nil, err
	}
	life, cancel := context.WithCancel(ctx)
	a := &lfArchive{name: name, local: outer.LocalFiles, ready: make(chan struct{}), refs: 1}
	go func() {
		defer close(a.ready)
		a.index, a.err = archivefs.Index(life, filepath.Base(name), src, size)
	}()
	a.closeSource = func() {
		cancel()
		src.Close()
		<-a.ready
	}
	closeArchive := func() {
		a.release()
		if a.previewDir != "" {
			os.RemoveAll(a.previewDir)
		}
	}
	return LFOptions{
		Dir: ".", Host: outer.Host, Title: outer.Title, archive: a, ReadDir: a.readDir,
		Join: func(d, n string) string { return path.Join(d, n) }, Parent: path.Dir,
		Input: outer.Input, Output: outer.Output,
	}, closeArchive, nil
}
