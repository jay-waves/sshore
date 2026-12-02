package termui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/files"
)

const (
	lfCompactDepth   = 8
	lfReadAheadLimit = 256
)

type lfResult struct {
	path       string
	entries    []files.DirEntry
	err        error
	background bool
}

type lfCacheEntry struct {
	entries []files.DirEntry
	expires time.Time
	byTime  bool
	limited bool // An accessible directory whose listing exceeded the read-ahead budget.
}

type lfPane struct {
	entries []files.DirEntry
	err     error
	loading bool
	resolve func(files.DirEntry) lfRow
}

func (p lfPane) row(entry files.DirEntry) lfRow {
	if p.resolve != nil {
		return p.resolve(entry)
	}
	return lfRow{label: entry.Name}
}

type lfRow struct {
	label string
	path  string
	next  string // First directory in the chain whose contents are unknown.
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
	selected    int
	tried       map[string]bool // Whether a read was attempted, with true meaning a full preview.
	readAhead   context.CancelFunc
	canceled    bool
}

func newLFListings(ctx context.Context, options LFOptions, byTime bool) *lfListings {
	return &lfListings{
		ctx: ctx, options: options, byTime: byTime, results: make(chan lfResult, 16),
		cache: make(map[string]lfCacheEntry), inflight: make(map[string]bool),
		tried: make(map[string]bool),
	}
}

func (l *lfListings) send(result lfResult) {
	select {
	case l.results <- result:
	case <-l.ctx.Done():
	}
}

func (l *lfListings) setPane(pane int, view lfPane) {
	if dir := l.paths[pane]; dir != "" {
		view.resolve = func(entry files.DirEntry) lfRow { return l.row(dir, entry) }
	}
	l.panes[pane] = view
	if pane == 0 {
		l.parentIndex = slices.IndexFunc(view.entries, func(e files.DirEntry) bool {
			return l.options.Join(l.paths[0], e.Name) == l.paths[1]
		})
	}
}

func (l *lfListings) child(dir string, entry files.DirEntry) string {
	if !entry.IsDir || entry.Name == "" || entry.Name == "." || entry.Name == ".." || strings.ContainsAny(entry.Name, "/\x00") {
		return ""
	}
	child := l.options.Join(dir, entry.Name)
	if child == dir || l.options.Parent(child) != dir {
		return ""
	}
	return child
}

func (l *lfListings) row(dir string, entry files.DirEntry) lfRow {
	if entry.Name == "." {
		return lfRow{label: entry.Name, path: dir}
	}
	row := lfRow{label: entry.Name, path: l.options.Join(dir, entry.Name)}
	child := l.child(dir, entry)
	for depth := range lfCompactDepth {
		if child == "" {
			break
		}
		item, ok := l.cache[child]
		if !ok {
			row.next = child
			break
		}
		if depth > 0 {
			row.label += "/" + entry.Name
			row.path = child
		}
		if len(item.entries) != 1 {
			break
		}
		entry = item.entries[0]
		child = l.child(child, entry)
	}
	return row
}

func (l *lfListings) showCached(pane int) bool {
	dir := l.paths[pane]
	item, ok := l.cache[dir]
	if !ok || item.limited {
		return false
	}
	if item.byTime != l.byTime {
		sortLFEntries(item.entries, l.byTime)
		item.byTime = l.byTime
		l.cache[dir] = item
	}
	l.setPane(pane, lfPane{entries: item.entries})
	return true
}

// prepare displays a cached listing or reports that a new read is needed.
func (l *lfListings) prepare(pane int, dir string) bool {
	l.paths[pane] = dir
	if l.showCached(pane) {
		return false
	}
	l.setPane(pane, lfPane{loading: true})
	return !l.inflight[dir]
}

func (l *lfListings) read(dir string) {
	l.inflight[dir] = true
	go func() {
		entries, err := l.options.ReadDir(l.ctx, dir)
		l.send(lfResult{path: dir, entries: entries, err: err})
	}()
}

func (l *lfListings) open(current string) {
	l.cancelReadAhead()
	l.paths = [3]string{}
	l.panes = [3]lfPane{}
	l.parentIndex = -1
	now := time.Now()
	for path, item := range l.cache {
		if !now.Before(item.expires) {
			delete(l.cache, path)
		}
	}
	parent := l.options.Parent(current)
	readCurrent := l.prepare(1, current)
	readParent := parent != "" && parent != current && l.prepare(0, parent)
	if readCurrent {
		l.read(current)
	}
	if readParent {
		l.read(parent)
	}
}

func (l *lfListings) preview(index int) {
	l.cancelReadAhead()
	l.selected = index
	clear(l.tried)
	l.paths[2] = ""
	l.panes[2] = lfPane{}
	entries := l.panes[1].entries
	if index < len(entries) {
		if dir := l.child(l.paths[1], entries[index]); dir != "" {
			l.paths[2] = dir
			l.panes[2].loading = true
		}
		if l.paths[2] != "" || l.options.ReadAhead != nil {
			l.hover = time.After(100 * time.Millisecond)
		}
	}
}

func (l *lfListings) cancelReadAhead() {
	l.hover = nil
	if l.readAhead != nil {
		l.canceled = true
		l.readAhead()
	}
}

func (l *lfListings) probe(dir string, preview bool) {
	l.tried[dir] = preview
	ctx, cancel := context.WithTimeout(l.ctx, 2*time.Second)
	l.readAhead, l.canceled = cancel, false
	go func() {
		var entries []files.DirEntry
		err := ctx.Err()
		if err == nil {
			if preview {
				entries, err = l.options.ReadDir(ctx, dir)
			} else {
				entries, err = l.options.ReadAhead(ctx, dir, lfReadAheadLimit)
			}
		}
		if ctx.Err() != nil {
			entries, err = nil, ctx.Err()
		}
		l.send(lfResult{path: dir, entries: entries, err: err, background: true})
	}()
}

// Use one idle reader, first for the preview, then for the nearby directories.
// Follow single children only and let a foreground read bypass an in-flight probe.
func (l *lfListings) continuePreview() {
	entries, dir := l.panes[1].entries, l.paths[1]
	if l.hover != nil || l.selected >= len(entries) {
		return
	}
	if entry := entries[l.selected]; l.child(dir, entry) != "" {
		path := l.row(dir, entry).path
		if path != l.paths[2] {
			l.paths[2] = path
			l.setPane(2, lfPane{loading: true})
		}
		l.showCached(2)
	}
	if l.readAhead != nil || len(l.inflight) != 0 {
		return
	}
	if path := l.paths[2]; path != "" && l.panes[2].loading && !l.tried[path] {
		l.probe(path, true)
		return
	}
	if l.options.ReadAhead == nil {
		return
	}
	for _, i := range [...]int{l.selected, l.selected + 1, l.selected - 1, l.selected + 2} {
		if i < 0 || i >= len(entries) {
			continue
		}
		next := l.row(dir, entries[i]).next
		if _, tried := l.tried[next]; next != "" && !tried {
			l.probe(next, false)
			return
		}
	}
}

func lfSmallListing(entries []files.DirEntry) bool {
	if len(entries) > lfReadAheadLimit {
		return false
	}
	var bytes int
	for _, entry := range entries {
		bytes += len(entry.Name)
	}
	return bytes <= 64<<10
}

// accept reports whether the current listing changed and needs a cursor update.
func (l *lfListings) accept(result lfResult) bool {
	limited := false
	if result.background {
		l.readAhead()
		l.readAhead = nil
		if l.canceled {
			return false
		}
		limited = errors.Is(result.err, files.ErrDirectoryLimit) ||
			(result.err == nil && !l.tried[result.path] && !lfSmallListing(result.entries))
		if limited {
			result.entries = nil
		}
	} else {
		delete(l.inflight, result.path)
	}
	if result.err == nil || limited {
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
		l.cache[result.path] = lfCacheEntry{result.entries, time.Now().Add(2 * time.Second), l.byTime, limited}
	} else {
		delete(l.cache, result.path)
	}
	if limited {
		return false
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
