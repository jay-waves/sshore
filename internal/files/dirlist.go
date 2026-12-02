package files

import (
	"errors"
	"io"
	"io/fs"
	"strings"
	"time"
)

type DirEntry struct {
	Name    string
	IsDir   bool
	ModTime time.Time `json:",omitzero"`
}

func FromDirEntries(entries []fs.DirEntry, err error) ([]DirEntry, error) {
	return fromDirEntries(entries, err, false)
}

func DirEntriesWithModTimes(entries []fs.DirEntry, err error) ([]DirEntry, error) {
	return fromDirEntries(entries, err, true)
}

var ErrDirectoryLimit = errors.New("directory exceeds the prefetch limit")

// ReadDirWithinLimit returns a complete small listing. Partial listings cannot
// establish that a directory has exactly one entry.
func ReadDirWithinLimit(read func(int) ([]fs.DirEntry, error), limit int) ([]DirEntry, error) {
	entries, err := read(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > limit {
		return nil, ErrDirectoryLimit
	}
	return DirEntriesWithModTimes(entries, nil)
}

func fromDirEntries(entries []fs.DirEntry, err error, times bool) ([]DirEntry, error) {
	if err != nil {
		return nil, err
	}
	list := make([]DirEntry, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00") {
			item := DirEntry{Name: name, IsDir: entry.IsDir()}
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
