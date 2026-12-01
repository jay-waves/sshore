package termui

import (
	"context"
	"slices"
	"time"

	"github.com/jay-waves/sshore/internal/files/dirlist"
)

type lfResult struct {
	path    string
	entries []dirlist.Entry
	err     error
}

type lfCacheEntry struct {
	entries []dirlist.Entry
	expires time.Time
	byTime  bool
}

type lfPane struct {
	entries []dirlist.Entry
	err     error
	loading bool
}

// The picker owns the panes and their short-lived listings. Directory readers
// return results on a channel so only the picker updates the displayed state.
type lfListings struct {
	ctx         context.Context
	options     LFOptions
	results     chan lfResult
	cache       map[string]lfCacheEntry
	inflight    map[string]bool
	paths       [3]string
	panes       [3]lfPane
	byTime      bool
	parentIndex int
	hover       <-chan time.Time
}

func newLFListings(ctx context.Context, options LFOptions, byTime bool) *lfListings {
	return &lfListings{
		ctx: ctx, options: options, byTime: byTime, results: make(chan lfResult, 16),
		cache: make(map[string]lfCacheEntry), inflight: make(map[string]bool),
	}
}

func (l *lfListings) send(dir string, entries []dirlist.Entry, err error) {
	select {
	case l.results <- lfResult{dir, entries, err}:
	case <-l.ctx.Done():
	}
}

func (l *lfListings) setPane(pane int, view lfPane) {
	l.panes[pane] = view
	if pane == 0 {
		l.parentIndex = slices.IndexFunc(view.entries, func(e dirlist.Entry) bool {
			return l.options.Join(l.paths[0], e.Name) == l.paths[1]
		})
	}
}

// prepare displays a cached listing or reports that a new read is needed.
func (l *lfListings) prepare(pane int, dir string) bool {
	l.paths[pane] = dir
	if item, ok := l.cache[dir]; ok && time.Now().Before(item.expires) {
		if item.byTime != l.byTime {
			sortLFEntries(item.entries, l.byTime)
			item.byTime = l.byTime
			l.cache[dir] = item
		}
		l.setPane(pane, lfPane{entries: item.entries})
		return false
	}
	l.setPane(pane, lfPane{loading: true})
	return !l.inflight[dir]
}

func (l *lfListings) read(dir string) {
	l.inflight[dir] = true
	go func() {
		entries, err := l.options.ReadDir(l.ctx, dir)
		l.send(dir, entries, err)
	}()
}

func (l *lfListings) open(current string) {
	l.hover = nil
	l.paths = [3]string{}
	l.panes = [3]lfPane{}
	l.parentIndex = -1
	parent := l.options.Parent(current)
	readCurrent := l.prepare(1, current)
	readParent := parent != current && l.prepare(0, parent)
	if readCurrent && readParent && parent != "" && l.options.ReadPair != nil {
		l.inflight[parent], l.inflight[current] = true, true
		go func() {
			entries, err, siblings, parentErr := l.options.ReadPair(l.ctx, current, parent)
			l.send(current, entries, err)
			l.send(parent, siblings, parentErr)
		}()
		return
	}
	if readCurrent {
		l.read(current)
	}
	if readParent {
		l.read(parent)
	}
}

func (l *lfListings) preview(index int) {
	l.paths[2] = ""
	l.panes[2] = lfPane{}
	l.hover = nil
	entries := l.panes[1].entries
	if index < len(entries) && entries[index].IsDir && entries[index].Name != "." {
		l.paths[2] = l.options.Join(l.paths[1], entries[index].Name)
		l.panes[2].loading = true
		l.hover = time.After(100 * time.Millisecond)
	}
}

func (l *lfListings) loadPreview() {
	l.hover = nil
	if dir := l.paths[2]; dir != "" && l.prepare(2, dir) {
		l.read(dir)
	}
}

// accept reports whether the current listing changed and needs a cursor update.
func (l *lfListings) accept(result lfResult) bool {
	delete(l.inflight, result.path)
	if result.err == nil {
		result.entries = slices.Clone(result.entries)
		sortLFEntries(result.entries, l.byTime)
		if len(l.cache) >= 64 {
			var oldest string
			var expiry time.Time
			for p, item := range l.cache {
				if oldest == "" || item.expires.Before(expiry) {
					oldest, expiry = p, item.expires
				}
			}
			delete(l.cache, oldest)
		}
		l.cache[result.path] = lfCacheEntry{result.entries, time.Now().Add(2 * time.Second), l.byTime}
	}
	updated := false
	for pane, path := range l.paths {
		if path == result.path && path != "" && (pane != 2 || l.hover == nil) {
			l.setPane(pane, lfPane{entries: result.entries, err: result.err})
			updated = updated || pane == 1
		}
	}
	return updated
}
