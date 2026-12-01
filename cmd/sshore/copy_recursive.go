package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/termui"
)

type copyFilesystem struct {
	clean, base func(string) string
	join        func(...string) string
	lstat       func(string) (fs.FileInfo, error)
	dirFS       func(string) fs.FS
	mkdir       func(string, fs.FileMode) error
}

type recursiveCopyEntry struct {
	fileCopy
	directory bool
}

func copyFilesystems(client *copyfs.Client) (copyFilesystem, copyFilesystem) {
	local := copyFilesystem{
		clean: filepath.Clean, base: filepath.Base, join: filepath.Join,
		lstat: os.Lstat, dirFS: os.DirFS, mkdir: os.Mkdir,
	}
	remote := copyFilesystem{
		clean: path.Clean, base: path.Base, join: path.Join,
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
		if targetDir && !exactTarget {
			name := sourceFS.base(source)
			if name != "." {
				if err := files.ValidateName(name); err != nil {
					return err
				}
				destination = targetFS.join(target, name)
			}
		}
		tree, err := sourceFS.plan(ctx, source, destination, targetFS, !o.upload)
		if err != nil {
			return fmt.Errorf("prepare copy of %s: %w", cleanText(source), err)
		}
		for _, entry := range tree {
			if destinations[entry.target] {
				return fmt.Errorf("duplicate destination: %s", cleanText(entry.target))
			}
			destinations[entry.target] = true
		}
		entries = append(entries, tree...)
	}

	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := entry.copy(ctx, client, targetFS, o.upload); err != nil {
			return fmt.Errorf("copy %s to %s: %w", cleanText(entry.source), cleanText(entry.target), err)
		}
	}
	termui.Log(os.Stderr, "", termui.Success, "Copied %d entries to %s\n", len(entries), cleanText(o.target.path))
	return nil
}

func (side copyFilesystem) plan(ctx context.Context, source, destination string, target copyFilesystem, sizes bool) ([]recursiveCopyEntry, error) {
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
		if sizes && !entry.IsDir() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			file.downloadSize = info.Size()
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

func (entry recursiveCopyEntry) copy(ctx context.Context, client *copyfs.Client, targetFS copyFilesystem, upload bool) error {
	if entry.directory {
		info, err := targetFS.lstat(entry.target)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return targetFS.mkdir(entry.target, 0755)
		case err != nil:
			return err
		case !info.IsDir():
			return fmt.Errorf("destination must be a directory")
		default:
			return nil
		}
	}
	if err := copyfs.CheckTarget(entry.target, targetFS.lstat); err != nil {
		return err
	}
	if upload {
		if err := files.ValidateName(path.Base(entry.target)); err != nil {
			return err
		}
		source, err := copyfs.OpenSource(entry.source)
		if err != nil {
			return err
		}
		defer source.Close()
		entry.opened = source
	}
	return entry.transfer(ctx, client, "")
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
