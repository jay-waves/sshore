//go:build linux || windows

package mountfs

import (
	"context"
	"errors"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/pkg/sftp/v2/localfs"
)

type directoryWatcher struct{ *fsnotify.Watcher }

func (w directoryWatcher) WatchDirectory(dir, remove string) error {
	if remove != "" {
		name, err := localfs.DecodePath(remove)
		if err != nil {
			return err
		}
		_ = w.Remove(name)
	}
	name, err := localfs.DecodePath(dir)
	if err != nil {
		return err
	}
	info, err := os.Stat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("watch requires a directory")
	}
	watches := w.WatchList()
	if len(watches) >= ftpWatchLimit && !slices.Contains(watches, name) {
		return errors.New("watch limit reached")
	}
	return w.Add(name)
}

func (w directoryWatcher) Changes(ctx context.Context, notify func(string) error) {
	// Keep draining OS events while a previous batch waits for the carrier.
	ctx, cancel := context.WithCancel(ctx)
	batches := make(chan watchChanges)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(batches)
		var changes watchChanges
		var ready chan<- watchChanges
		for {
			select {
			case <-ctx.Done():
				return
			case e, ok := <-w.Events:
				if !ok {
					return
				}
				name, err := localfs.EncodePath(e.Name)
				changes.add(path.Dir(name), err != nil || e.Has(fsnotify.Remove) || e.Has(fsnotify.Rename))
				if !changes.reset && slices.Contains(w.WatchList(), e.Name) {
					changes.add(name, false)
				}
			case _, ok := <-w.Errors:
				if !ok {
					return
				}
				changes.add("", true)
			case ready <- changes:
				changes = watchChanges{}
				ready = nil
				continue
			}
			ready = batches
		}
	}()
	defer func() {
		cancel()
		<-done
	}()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		select {
		case <-ctx.Done():
			return
		case changes, ok := <-batches:
			if !ok {
				return
			}
			if changes.reset {
				if notify("") != nil {
					return
				}
			} else {
				for dir := range changes.dirs {
					if notify(dir) != nil {
						return
					}
				}
			}
			timer.Reset(50 * time.Millisecond)
		}
	}
}

func validFTPWatchPath(p string) bool {
	return len(p) <= 4096 && strings.HasPrefix(p, "/") && !strings.ContainsRune(p, 0) && path.Clean(p) == p
}

// Coalesce by directory while the network writer is busy. Lost detail always
// becomes a full reset rather than an incomplete invalidation list.
type watchChanges struct {
	dirs  map[string]struct{}
	reset bool
}

func (c *watchChanges) add(dir string, reset bool) {
	if c.reset {
		return
	}
	if !reset && validFTPWatchPath(dir) {
		if c.dirs == nil {
			c.dirs = make(map[string]struct{})
		}
		c.dirs[dir] = struct{}{}
		if len(c.dirs) <= ftpWatchLimit {
			return
		}
	}
	*c = watchChanges{reset: true}
}
