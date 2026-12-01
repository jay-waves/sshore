package copyfs

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/archivefs"
)

type Source struct {
	file *os.File
	name string
	size int64
}

func OpenSource(path string) (*Source, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("only ordinary files are supported")
	}
	original := info
	f, err := openSourceFile(path)
	if err != nil {
		return nil, err
	}
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(original, info) {
		f.Close()
		return nil, fmt.Errorf("not an ordinary file")
	}
	name := filepath.Base(path)
	if err := files.ValidateName(name); err != nil {
		f.Close()
		return nil, err
	}
	return &Source{file: f, name: name, size: info.Size()}, nil
}
func (f *Source) Close() { _ = f.file.Close() }

// CheckTarget verifies that a local or SFTP destination has no entry,
// including a dangling symlink.
func CheckTarget(target string, lstat func(string) (os.FileInfo, error)) error {
	_, err := lstat(target)
	if err == nil {
		return fmt.Errorf("destination already exists: %s", target)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func copyTempName() string { return ".sshore-" + rand.Text() + ".part" }

func stageCopyFile(target string) (*os.File, error) {
	if err := CheckTarget(target, os.Lstat); err != nil {
		return nil, err
	}
	return os.CreateTemp(filepath.Dir(target), ".sshore-*.part")
}

func discardCopyFile(file *os.File, temp string, remove func(string) error) error {
	_ = file.Close()
	err := remove(temp)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func publishStagedCopy(ctx context.Context, file *os.File, size int64, link func() error) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if info.Size() != size {
		return fmt.Errorf("incomplete file")
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The temporary file is on the same filesystem. Link fails if the
	// destination has appeared since preflight.
	if err := link(); err != nil {
		return fmt.Errorf("publish file without overwriting: %w", err)
	}
	return nil
}

func (f *Source) Name() string { return f.name }
func (f *Source) Size() int64  { return f.size }

// DownloadDestination checks a local save path without creating it. Publication
// must independently enforce no-clobber semantics when writing.
func DownloadDestination(path, name string) (string, error) {
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		path = filepath.Join(path, name)
	}
	if err := CheckTarget(path, os.Lstat); err != nil {
		return "", err
	}
	info, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("destination parent is not a directory")
	}
	return path, nil
}

func OpenLocalArchive(name string) (archivefs.Source, int64, error) {
	source, err := OpenSource(name)
	if err != nil {
		return nil, 0, err
	}
	return source.file, source.size, nil
}

// SaveNew publishes a streamed member only after the complete read succeeds.
func SaveNew(ctx context.Context, target string, source io.Reader, size int64) error {
	f, err := stageCopyFile(target)
	if err != nil {
		return err
	}
	defer discardCopyFile(f, f.Name(), os.Remove)
	n := size
	if size >= 0 {
		err = CopyExactSize(f, source, size)
	} else {
		n, err = io.Copy(f, source)
	}
	if err != nil {
		return err
	}
	return publishStagedCopy(ctx, f, n, func() error { return os.Link(f.Name(), target) })
}
