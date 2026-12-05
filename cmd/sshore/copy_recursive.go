package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	logutil "github.com/jay-waves/sshore/internal/log"
	"github.com/jay-waves/sshore/internal/termui"
)

type copyFilesystem struct {
	clean, base, parent func(string) string
	join                func(...string) string
	lstat               func(string) (fs.FileInfo, error)
	dirFS               func(string) fs.FS
	mkdir               func(string, fs.FileMode) error
}

type recursiveCopyEntry struct {
	fileCopy
	directory bool
}

func copyFilesystems(client *copyfs.Client) (copyFilesystem, copyFilesystem) {
	local := copyFilesystem{
		clean: filepath.Clean, base: filepath.Base, parent: filepath.Dir, join: filepath.Join,
		lstat: os.Lstat, dirFS: os.DirFS, mkdir: os.Mkdir,
	}
	remote := copyFilesystem{
		clean: path.Clean, base: path.Base, parent: path.Dir, join: path.Join,
		lstat: client.Lstat, mkdir: client.Mkdir,
		dirFS: client.DirFS,
	}
	return local, remote
}

func executeRecursiveCopy(ctx context.Context, client *copyfs.Client, o copyOptions, exactTarget bool) error {
	local, remote := copyFilesystems(client)
	sourceFS, targetFS := remote, local
	if o.upload {
		sourceFS, targetFS = local, remote
	}
	target := targetFS.clean(o.target.path)
	targetDir, err := o.destinationIsDir(target, targetFS.lstat)
	if err != nil {
		return err
	}

	// Enumerate the sources before creating output, including when both sides
	// of the SSH connection can see the destination through the same filesystem.
	var entries []recursiveCopyEntry
	destinations := make(map[string]bool)
	for _, operand := range o.sources {
		source := sourceFS.clean(operand.path)
		destination := target
		container := targetDir
		if !container && !exactTarget {
			info, err := sourceFS.lstat(source)
			if err != nil {
				return err
			}
			container = info.IsDir()
		}
		if container && !exactTarget {
			name := sourceFS.base(source)
			if operand.contentsOnly || sourceFS.base(operand.path) == "." {
				name = "."
			}
			if name != "." {
				if err := files.ValidateName(name); err != nil {
					return err
				}
				destination = targetFS.join(target, name)
				if !targetDir {
					entries = append(entries, recursiveCopyEntry{fileCopy: fileCopy{target: target}, directory: true})
				}
			}
		}
		tree, err := sourceFS.plan(ctx, source, destination, targetFS)
		if err != nil {
			return fmt.Errorf("prepare copy of %s: %w", cleanText(source), err)
		}
		if operand.contentsOnly && !tree[0].directory {
			return fmt.Errorf("source must be a directory: %s", cleanText(source))
		}
		for _, entry := range tree {
			if dir, exists := destinations[entry.target]; exists && !(dir && entry.directory) {
				return fmt.Errorf("duplicate destination: %s", cleanText(entry.target))
			}
			destinations[entry.target] = entry.directory
		}
		entries = append(entries, tree...)
	}

	copier := recursiveCopier{client: client, target: targetFS, options: o}
	err = termui.RunProgress(os.Stderr, "Copy to "+cleanText(o.target.path), -1, func(progress *atomic.Int64) error {
		return copier.run(ctx, entries, progress)
	})
	logutil.New(os.Stderr).Info(fmt.Sprintf("Copied %d entries to %s, skipped %d matching files", copier.copied, cleanText(o.target.path), copier.skipped))
	return err
}

// Keep fewer files in flight than the copy server's 32 open uploads.
const recursiveCopyWindow = 16

type recursiveCopier struct {
	client          *copyfs.Client
	target          copyFilesystem
	options         copyOptions
	largeFile       sync.Mutex
	copied, skipped int
}

func (c *recursiveCopier) run(ctx context.Context, entries []recursiveCopyEntry, progress *atomic.Int64) error {
	var problems []error
	blockedDirs := make(map[string]bool)
	for len(entries) != 0 {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(problems, err)...)
		}
		first := entries[0]
		parent := c.target.parent(first.target)
		if blockedDirs[parent] {
			if first.directory {
				blockedDirs[first.target] = true
			}
			entries = entries[1:]
			continue
		}
		// Resolve directories before their children. Files under a ready parent
		// can check metadata and publish independently on the same connection.
		n := 1
		if !first.directory {
			for n < min(len(entries), recursiveCopyWindow) && !entries[n].directory && c.target.parent(entries[n].target) == parent {
				n++
			}
		}
		group := entries[:n]
		entries = entries[n:]
		type outcome struct {
			created bool
			err     error
		}
		results := make([]outcome, len(group))
		var workers sync.WaitGroup
		for i, entry := range group {
			copyOne := func() {
				results[i].created, results[i].err = c.copyEntry(ctx, entry, progress)
			}
			if len(group) == 1 {
				copyOne()
			} else {
				workers.Go(copyOne)
			}
		}
		workers.Wait()
		// Report in source order after all files in flight have released their handles.
		failed := false
		for i, result := range results {
			entry := group[i]
			switch {
			case errors.Is(result.err, errCopyConflict):
				problems = append(problems, fmt.Errorf("%w: %s", errCopyConflict, cleanText(entry.target)))
				if entry.directory {
					blockedDirs[entry.target] = true
				}
			case result.err != nil:
				problems = append(problems, fmt.Errorf("copy %s to %s: %w", cleanText(entry.source), cleanText(entry.target), result.err))
				failed = true
			case result.created:
				c.copied++
			case !entry.directory:
				c.skipped++
			}
		}
		if failed {
			return errors.Join(problems...)
		}
	}
	return errors.Join(problems...)
}

func (side copyFilesystem) plan(ctx context.Context, source, destination string, target copyFilesystem) ([]recursiveCopyEntry, error) {
	var entries []recursiveCopyEntry
	err := side.walk(source, func(rel string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if rel != "." {
			if err := files.ValidateName(entry.Name()); err != nil {
				return err
			}
		}
		from, to := side.join(source, rel), target.join(destination, rel)
		if entry.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("symbolic link: %s", cleanText(from))
		}
		if !entry.IsDir() && !entry.Type().IsRegular() {
			return fmt.Errorf("%s: recursive copy supports only directories and ordinary files", cleanText(from))
		}
		file := fileCopy{source: from, target: to}
		if !entry.IsDir() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			file.downloadSize, file.modified = info.Size(), info.ModTime()
		}
		entries = append(entries, recursiveCopyEntry{fileCopy: file, directory: entry.IsDir()})
		return nil
	})
	return entries, err
}

func (side copyFilesystem) walk(source string, visit fs.WalkDirFunc) error {
	// WalkDir follows a symlink at its root. Inspect the operand itself first.
	info, err := side.lstat(source)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return visit(".", fs.FileInfoToDirEntry(info), nil)
	}
	return fs.WalkDir(side.dirFS(source), ".", visit)
}

var errCopyConflict = errors.New("destination conflicts")

// Existing entries are compared in place. New files still use no-overwrite publication.
func (c *recursiveCopier) copyEntry(ctx context.Context, entry recursiveCopyEntry, progress *atomic.Int64) (created bool, err error) {
	info, err := c.target.lstat(entry.target)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	// Large payloads fill the data pipeline on their own. Their metadata
	// still overlaps, including on a retry where every large file matches.
	if entry.downloadSize >= files.SFTPDataLength && (err != nil || c.options.checksum) {
		c.largeFile.Lock()
		defer c.largeFile.Unlock()
		if stop := ctx.Err(); stop != nil {
			return false, stop
		}
	}
	if err == nil {
		if entry.directory && info.IsDir() {
			return false, nil
		}
		if entry.directory || !info.Mode().IsRegular() {
			return false, errCopyConflict
		}
		if info.Size() != entry.downloadSize {
			return false, errCopyConflict
		}
		same := info.ModTime().Unix() == entry.modified.Unix()
		if c.options.checksum {
			local, remote := entry.target, entry.source
			if c.options.upload {
				local, remote = entry.source, entry.target
			}
			same, err = c.client.SameFileContents(ctx, local, remote, info.Size())
			if err != nil {
				return false, err
			}
		}
		if !same {
			return false, errCopyConflict
		}
		return false, nil
	}
	if entry.directory {
		return true, c.target.mkdir(entry.target, 0755)
	}
	if c.options.upload {
		if err := files.ValidateName(path.Base(entry.target)); err != nil {
			return false, err
		}
		source, err := copyfs.OpenSource(entry.source)
		if err != nil {
			return false, err
		}
		defer source.Close()
		if source.Size() != entry.downloadSize {
			return false, fmt.Errorf("source size changed")
		}
		entry.opened = source
	}
	return true, entry.transferData(ctx, c.client, progress)
}

func checkCopyDirectory(name string, allowMissing bool) error {
	info, err := os.Lstat(name)
	if allowMissing && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("must be a directory: %s", cleanText(name))
	}
	return nil
}
