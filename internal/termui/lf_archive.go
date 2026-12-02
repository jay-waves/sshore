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
	"github.com/jay-waves/sshore/internal/files/zipfs"
)

type lfArchive struct {
	name       string
	ready      chan struct{}
	index      *zipfs.Archive
	err        error
	previewDir string
	close      func()
}

func openLFArchive(ctx context.Context, outer LFOptions, name string) (*LFOptions, error) {
	src, size, err := outer.OpenArchive(name)
	if err != nil {
		return nil, err
	}
	life, cancel := context.WithCancel(ctx)
	a := &lfArchive{name: name, ready: make(chan struct{})}
	go func() {
		defer close(a.ready)
		a.index, a.err = zipfs.Index(life, filepath.Base(name), src, size)
	}()
	a.close = func() {
		cancel()
		_ = src.Close()
		<-a.ready
		if a.previewDir != "" {
			_ = os.RemoveAll(a.previewDir)
		}
	}
	return &LFOptions{
		Dir: ".", archive: a, Host: outer.Host, Title: outer.Title, LocalFiles: outer.LocalFiles,
		Join: func(d, n string) string { return path.Join(d, n) }, Parent: path.Dir,
		ReadDir: a.readDir,
	}, nil
}

func (a *lfArchive) wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-a.ready:
		return a.err
	}
}

func (a *lfArchive) readDir(ctx context.Context, dir string) ([]files.DirEntry, error) {
	if err := a.wait(ctx); err != nil {
		return nil, err
	}
	return a.index.ReadDir(dir)
}

func (a *lfArchive) preview(ctx context.Context, member string, key rune) error {
	if err := a.wait(ctx); err != nil {
		return err
	}
	m, err := a.index.Member(member)
	if err != nil {
		return err
	}
	base := path.Base(member)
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
	name := filepath.Join(dir, base)
	file, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		_, err = m.Preview(file)
		err = errors.Join(err, file.Close())
	}
	if err == nil {
		err = openLFFile(ctx, key, name)
	}
	if err != nil || key == 'i' {
		_ = os.RemoveAll(dir)
	}
	if errors.Is(err, zipfs.ErrPreviewLimit) && key == 'o' && strings.HasSuffix(strings.ToLower(a.name), ".zip") {
		fmt.Fprintln(os.Stderr, "File exceeds 128 MiB; opening the original ZIP.")
		return openLFPath(ctx, a.name)
	}
	return err
}

func archiveMemberPath(archive, dir string) string {
	if dir == "." {
		dir = ""
	}
	return archive + "!/" + dir
}
