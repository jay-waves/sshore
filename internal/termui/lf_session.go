package termui

import (
	"context"
	"errors"
)

type browseSession struct {
	hosts    [2]string
	side     int
	focus    string
	sortTime bool
	paired   bool
	event    rune
}

type browseTab struct {
	files   LFOptions
	archive *LFOptions
}

type BrowsedDirectory struct {
	Path       string
	Local      bool
	SwitchHost bool
}

// LFPosition remembers a view between foreground visits without keeping files open.
type LFPosition struct {
	dir, focus                        string
	archive, archiveDir, archiveFocus string
	sortTime                          bool
}

func (t *browseTab) close() {
	if t.archive != nil {
		t.archive.archive.close()
		t.archive = nil
	}
}

// Each side keeps its directory and cursor.
func (c *LocalConsole) Browse(ctx context.Context, local LFOptions, remote *LFOptions) (BrowsedDirectory, error) {
	tabs := [2]browseTab{{files: local}}
	defer tabs[0].close()
	defer tabs[1].close()
	state := browseSession{paired: local.Position != nil}
	if p := local.Position; p != nil && p.dir != "" {
		tab := &tabs[0]
		tab.files.Dir, tab.files.reveal, state.sortTime = p.dir, p.focus, p.sortTime
		if p.archive != "" {
			archive, err := openLFArchive(ctx, tab.files, p.archive)
			if err != nil {
				tab.files.notice = err.Error()
			} else {
				archive.Dir, archive.reveal = p.archiveDir, p.archiveFocus
				tab.archive = archive
			}
		}
	}
	if remote != nil {
		tabs[1].files = *remote
		state.hosts = [2]string{local.Host + " (here)", remote.Host}
		state.side = 1
	}
	for {
		tab := &tabs[state.side]
		view := &tab.files
		if tab.archive != nil {
			view = tab.archive
		}
		view.browse = &state
		terminal, err := openPickerTerminal(ctx)
		if err != nil {
			return BrowsedDirectory{}, err
		}
		dir, err := runLF(ctx, *view, terminal)
		if err := errors.Join(err, terminal.close()); err != nil {
			return BrowsedDirectory{}, err
		}
		view.Dir, view.reveal, view.notice = dir, state.focus, ""
		switch state.event {
		case 'q':
			return BrowsedDirectory{Path: tab.files.Dir, Local: tab.files.LocalFiles}, nil
		case '\t':
			if p := local.Position; p != nil {
				*p = LFPosition{dir: tab.files.Dir, focus: tab.files.reveal, sortTime: state.sortTime}
				if tab.archive != nil {
					p.archive, p.archiveDir, p.archiveFocus = view.archive.name, dir, state.focus
				}
				return BrowsedDirectory{SwitchHost: true}, nil
			}
			state.side = 1 - state.side
		case 'a', 'r':
			name := state.focus
			if state.event == 'r' {
				if view.archive == nil {
					continue
				}
				name = view.archive.name
			}
			archive, err := openLFArchive(ctx, tab.files, name)
			if err != nil {
				view.notice = err.Error()
				continue
			}
			if state.event == 'r' {
				archive.Dir, archive.reveal = dir, state.focus
			}
			tab.close()
			tab.archive = archive
			continue
		case 'e', 'i', 'o':
			if err := c.Close(); err != nil {
				return BrowsedDirectory{}, err
			}
			var err error
			if view.archive != nil {
				err = view.archive.preview(ctx, state.focus, state.event)
			} else {
				err = openLFFile(ctx, state.event, state.focus)
			}
			if openErr := c.open(); openErr != nil {
				return BrowsedDirectory{}, errors.Join(err, openErr)
			}
			if err != nil {
				view.notice = err.Error()
			}
			continue
		case 'h':
			tab.close()
			continue
		case 's':
			continue
		}
	}
}
