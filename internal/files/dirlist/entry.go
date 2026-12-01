// Package dirlist describes file listings shared by local and remote browsers.
package dirlist

import (
	"io/fs"
	"strings"
	"time"
)

type Entry struct {
	Name    string
	IsDir   bool
	ModTime time.Time `json:",omitzero"`
}

func FromDirEntries(entries []fs.DirEntry, err error) ([]Entry, error) {
	return fromDirEntries(entries, err, false)
}

func WithModTimes(entries []fs.DirEntry, err error) ([]Entry, error) {
	return fromDirEntries(entries, err, true)
}

func fromDirEntries(entries []fs.DirEntry, err error, times bool) ([]Entry, error) {
	if err != nil {
		return nil, err
	}
	list := make([]Entry, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00") {
			item := Entry{Name: name, IsDir: entry.IsDir()}
			if times {
				if info, e := entry.Info(); e == nil {
					item.ModTime = info.ModTime()
				}
			}
			list = append(list, item)
		}
	}
	return list, nil
}
