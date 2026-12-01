package termui

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/archivefs"
	"github.com/jay-waves/sshore/internal/files/dirlist"
)

// BrowseItem paths are native to their side. Archive members use slash paths.
type BrowseItem struct {
	Side    int
	Path    string
	archive string
	Member  *archivefs.Member
	owner   *lfArchive
	IsDir   bool
	Size    int64
}

func (i BrowseItem) release() {
	if i.owner != nil {
		i.owner.release()
	}
}

// The local side is index 0. A configured SSH host is index 1.
type BrowseOps struct {
	Paste func(context.Context, BrowseItem, int, string) error
	Mount func(remote, local string) error
	Shell func(side int, dir string) error
}
type browseSession struct {
	side       int
	paired     bool
	items      []BrowseItem
	event      rune
	dir, focus string
}

func (b *browseSession) item(o LFOptions, dir string, e dirlist.Entry) BrowseItem {
	item := BrowseItem{Side: b.side, Path: o.Join(dir, e.Name), IsDir: e.IsDir}
	if o.archive != nil {
		item.archive = o.archive.name
	}
	return item
}
func (b *browseSession) find(item BrowseItem) int {
	return slices.IndexFunc(b.items, func(i BrowseItem) bool {
		return i.Side == item.Side && i.Path == item.Path && i.archive == item.archive
	})
}
func (b *browseSession) marked(o LFOptions, dir string, e dirlist.Entry) bool {
	return len(b.items) > 0 && b.find(b.item(o, dir, e)) >= 0
}
func (b *browseSession) summary() string {
	if len(b.items) == 0 {
		return ""
	}
	var size int64
	var dirs, unknown int
	for _, i := range b.items {
		if i.IsDir {
			dirs++
		} else if i.Size < 0 {
			unknown++
		} else {
			size += i.Size
		}
	}
	s := fmt.Sprintf("%d selected · %s", len(b.items), FormatBytes(size))
	if dirs > 0 {
		s += fmt.Sprintf(" · %d directories (contents excluded)", dirs)
	}
	if unknown > 0 {
		s += fmt.Sprintf(" · %d unknown sizes", unknown)
	}
	return s
}

func (b *browseSession) key(key rune, o LFOptions, dir string, e dirlist.Entry) (bool, error) {
	item := b.item(o, dir, e)
	switch key {
	case ' ':
		if e.Name == "" {
			return false, nil
		}
		if i := b.find(item); i >= 0 {
			b.items[i].release()
			b.items = slices.Delete(b.items, i, i+1)
			return false, nil
		}
		if o.archive != nil {
			if e.IsDir {
				return false, errors.New("Mark individual archive files")
			}
			m, err := o.archive.index.Member(item.Path)
			if err != nil {
				return false, err
			}
			item.Size, item.Member, item.owner = m.Size, &m, o.archive
			o.archive.refs++
		} else if !e.IsDir {
			info, err := o.Lstat(item.Path)
			if err != nil {
				return false, err
			}
			if !info.Mode().IsRegular() {
				return false, errors.New("Mark an ordinary file or directory")
			}
			item.Size = info.Size()
		}
		b.items = append(b.items, item)
		return false, nil
	case '\t':
		if !b.paired {
			return false, nil
		}
	case 'p', 'm':
		if len(b.items) == 0 {
			return false, errors.New("Mark items with Space first")
		}
		if o.archive != nil {
			return false, errors.New("Choose a filesystem directory")
		}
		if key == 'm' && (!b.paired || len(b.items) != 1 || !b.items[0].IsDir || b.items[0].Side == b.side) {
			return false, errors.New("Mark one directory and enter a directory on the other machine")
		}
	case 'r':
		if e.Name == "" || e.Name == "." || o.archive != nil {
			return false, nil
		}
	case 's':
		if e.Name == "" || o.archive != nil {
			return false, nil
		}
	}
	b.event, b.dir, b.focus = key, dir, item.Path
	if key == 's' && e.IsDir {
		b.dir = item.Path
	}
	return true, nil
}

type browseTab struct {
	files, archive LFOptions
	closeArchive   func()
}

func (t *browseTab) view() *LFOptions {
	if t.closeArchive != nil {
		return &t.archive
	}
	return &t.files
}
func (t *browseTab) leaveArchive() {
	if t.closeArchive != nil {
		t.closeArchive()
		t.closeArchive = nil
	}
}

func (c *LocalConsole) Browse(ctx context.Context, local LFOptions, remote *LFOptions, ops BrowseOps) error {
	tabs := []browseTab{{files: local}}
	state := browseSession{paired: remote != nil}
	if remote != nil {
		tabs = append(tabs, browseTab{files: *remote})
		state.side = 1
	}
	defer func() {
		for _, item := range state.items {
			item.release()
		}
		for i := range tabs {
			tabs[i].leaveArchive()
		}
	}()
	for {
		t := &tabs[state.side]
		view := t.view()
		view.browse, view.console = &state, c
		if state.paired {
			labels := []string{local.Host, remote.Host}
			labels[state.side] = "[" + labels[state.side] + "]"
			view.Host = strings.Join(labels, "  |  ")
		}
		state.event = 0
		if _, err := PickLF(ctx, *view); err != nil {
			return err
		}
		view.Dir, view.reveal, view.notice = state.dir, state.focus, ""
		var err error
		switch state.event {
		case 'a':
			t.archive, t.closeArchive, err = openLFArchive(ctx, *view, state.focus)
		case 'h':
			t.leaveArchive()
		case '\t':
			state.side = 1 - state.side
		case 's':
			if err := c.Close(); err != nil {
				return err
			}
			return ops.Shell(state.side, state.dir)
		case 'r', 'p', 'm':
			if err := c.Close(); err != nil {
				return err
			}
			err = state.apply(ctx, view, ops)
			if openErr := c.open(); openErr != nil {
				return errors.Join(err, openErr)
			}
		}
		if err != nil {
			view.notice = err.Error()
		}
	}
}

func (state *browseSession) apply(ctx context.Context, view *LFOptions, ops BrowseOps) error {
	var err error
	switch state.event {
	case 'r':
		err = state.rename(view)
	case 'p':
		for len(state.items) > 0 {
			err = ops.Paste(ctx, state.items[0], state.side, state.dir)
			if err != nil {
				break
			}
			state.items[0].release()
			state.items[0] = BrowseItem{}
			state.items = state.items[1:]
		}
		if err == nil {
			view.notice = "Copied selection"
		}
	case 'm':
		src, dst := state.items[0].Path, state.dir
		if state.side == 1 {
			src, dst = dst, src
		}
		err = ops.Mount(src, dst)
		if err == nil {
			state.items = nil
			view.notice = "Mounted " + src
		}
	}
	return err
}

func (b *browseSession) rename(view *LFOptions) error {
	input, err := NewLocalInput()
	if err != nil {
		return err
	}
	defer input.Close()
	name, err := input.ReadPrefilled("Rename to: ", false, CleanText(filepath.Base(b.focus)))
	if err != nil {
		return err
	}
	if err := files.ValidateName(name); err != nil {
		return err
	}
	dest := view.Join(b.dir, name)
	if dest == b.focus {
		return nil
	}
	if err := view.Rename(b.focus, dest); err != nil {
		return err
	}
	for n := range b.items {
		item := &b.items[n]
		if item.Side != b.side {
			continue
		}
		field := &item.Path
		if item.archive != "" {
			field = &item.archive
		}
		*field = renamedPath(*view, *field, b.focus, dest)
	}
	view.reveal = dest
	return nil
}

func renamedPath(o LFOptions, p, old, new string) string {
	if p == old {
		return new
	}
	sep := "/"
	if o.LocalFiles {
		sep = string(filepath.Separator)
	}
	prefix := old + sep
	if tail, ok := strings.CutPrefix(p, prefix); ok {
		return o.Join(new, tail)
	}
	return p
}
