package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"sync/atomic"
	"syscall"

	"github.com/jay-waves/sshore/internal/compression"
	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/termui"
)

func executeCopyCommand(o copyOptions) (int, error) {
	var err error
	if o.upload {
		for i := range o.sources {
			o.sources[i].path, err = sys.ExpandHome(o.sources[i].path)
			if err != nil {
				return 1, err
			}
		}
	} else if o.target.path, err = sys.ExpandHome(o.target.path); err != nil {
		return 1, err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	err = withRemoteFiles(ctx, o.host, o.ssh, !o.noCompress, func(client *copyfs.Client, remoteHome string) error {
		if o.upload {
			o.target.path, err = files.ExpandRemoteHome(o.target.path, remoteHome)
			if err != nil {
				return err
			}
		} else {
			for i := range o.sources {
				o.sources[i].path, err = files.ExpandRemoteHome(o.sources[i].path, remoteHome)
				if err != nil {
					return err
				}
			}
		}
		if o.sources[0].stream {
			stopInput := context.AfterFunc(ctx, func() { _ = os.Stdin.Close() })
			defer stopInput()
		}
		if o.sources[0].stream || o.target.stream {
			return executeStreamCopy(client, o, os.Stdin, os.Stdout)
		}
		if o.recursive {
			return executeRecursiveCopy(ctx, client, o, false)
		}
		return executeCopy(ctx, client, o)
	})
	if err != nil {
		return 1, err
	}
	return 0, nil
}

func withRemoteFiles(ctx context.Context, host string, ssh []string, compress bool, run func(*copyfs.Client, string) error) error {
	codec := compression.FileCodec(compress)
	stream, err := startHostService(ctx, host, ssh, remoteServiceRequest{Operation: "cp-agent", Compression: codec})
	if err != nil {
		return err
	}
	defer stream.CloseAndWait()
	reply, err := negotiateSetup(stream, nil)
	if err != nil {
		return err
	}
	if err := checkPeerVersion(reply.SoftwareVersion, "copy agent"); err != nil {
		return err
	}
	if reply.Compression != codec {
		return fmt.Errorf("copy agent did not negotiate requested compression %q", codec)
	}
	return withCopyClient(ctx, compression.Files(stream, compress), func(client *copyfs.Client) error { return run(client, reply.HomeDirectory) })
}

func withCopyClient(ctx context.Context, stream io.ReadWriteCloser, run func(*copyfs.Client) error) error {
	client, err := copyfs.OpenClient(ctx, stream)
	if err != nil {
		return err
	}
	defer client.Close()
	return run(client)
}

type fileCopy struct {
	source, target string
	downloadSize   int64
	opened         *copyfs.Source
}

func (f fileCopy) size() int64 {
	if f.opened != nil {
		return f.opened.Size()
	}
	return f.downloadSize
}

func closeCopySource(source **copyfs.Source) {
	if *source != nil {
		(*source).Close()
		*source = nil
	}
}

func closeCopyBatch(batch []fileCopy) {
	for i := range batch {
		closeCopySource(&batch[i].opened)
	}
}

// A failed transfer leaves earlier files published. The caller owns cleanup
// for any sources still open when this returns.
func transferCopyBatch(batch []fileCopy, transfer func(int, fileCopy) error) (int, error) {
	for i, item := range batch {
		if err := transfer(i, item); err != nil {
			return i, err
		}
		closeCopySource(&batch[i].opened)
	}
	return len(batch), nil
}

func (f fileCopy) transfer(ctx context.Context, client *copyfs.Client, name string) error {
	if f.opened != nil {
		return termui.RunProgress(os.Stderr, "Upload "+f.opened.Name(), f.size(), func(progress *atomic.Int64) error {
			return client.UploadFile(f.opened, f.target, progress)
		})
	}
	if name == "" {
		name = path.Base(f.source)
	}
	return termui.RunProgress(os.Stderr, "Download "+name, f.size(), func(progress *atomic.Int64) error {
		return client.DownloadFile(ctx, f.source, f.target, f.size(), progress)
	})
}

func prepareFileRequest(kind string, paths []string, hint string, recursive bool) ([]operation, error) {
	if len(paths) > maxRequestItems {
		return nil, usage("at most %d files per copy", maxRequestItems)
	}
	ops := make([]operation, 0, len(paths))
	for _, path := range paths {
		absolute, err := sys.Abs(path)
		if err != nil {
			return nil, err
		}
		op := operation{Kind: kind, Path: absolute, LocalHint: hint, Recursive: recursive}
		if recursive {
			if err := checkCopyDirectory(absolute, false); err != nil {
				return nil, err
			}
			if kind == "download" {
				op.Name = filepath.Base(absolute)
			}
		} else if kind == "download" {
			f, err := copyfs.OpenSource(absolute)
			if err != nil {
				return nil, err
			}
			op.Name, op.Size = f.Name(), f.Size()
			f.Close()
		} else {
			info, err := os.Stat(absolute)
			if err != nil {
				return nil, err
			}
			if !info.IsDir() {
				return nil, fmt.Errorf("upload destination must be a directory")
			}
		}
		ops = append(ops, op)
	}
	return ops, nil
}

// Streams refer to this process, independently of origin endpoint selection.
func executeStreamCopy(client *copyfs.Client, o copyOptions, input io.Reader, output io.Writer) error {
	if o.upload {
		if err := files.ValidateName(path.Base(o.target.path)); err != nil {
			return err
		}
		if _, err := client.Lstat(o.target.path); err == nil {
			return fmt.Errorf("stdin requires a new destination filename: %s", o.target.path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return termui.RunProgress(os.Stderr, "Upload "+path.Base(o.target.path), -1, func(progress *atomic.Int64) error {
			return client.UploadStream(input, o.target.path, progress)
		})
	}
	source := o.sources[0].path
	size, err := client.RegularFileSize(source)
	if err != nil {
		return err
	}
	return termui.RunProgress(os.Stderr, "Download "+path.Base(source), size, func(progress *atomic.Int64) error {
		return client.DownloadTo(source, output, size, progress)
	})
}

func executeCopy(ctx context.Context, client *copyfs.Client, o copyOptions) error {
	items := make([]fileCopy, len(o.sources))
	defer closeCopyBatch(items)
	if err := prepareCopyBatch(client, o, items); err != nil {
		return err
	}
	completed, err := transferCopyBatch(items, func(_ int, item fileCopy) error {
		if err := item.transfer(ctx, client, ""); err != nil {
			return err
		}
		source, target := item.source, item.target
		if o.upload {
			target = o.host + ":" + target
		} else {
			source = o.host + ":" + source
		}
		termui.Log(os.Stderr, "", termui.Success, "Copied %s -> %s\n", cleanText(source), cleanText(target))
		return nil
	})
	if err != nil {
		return fmt.Errorf("%d completed, copy failed, %d not started: %w", completed, len(items)-completed-1, err)
	}
	return nil
}

func (o copyOptions) destinationIsDir(name string, stat func(string) (os.FileInfo, error)) (bool, error) {
	info, err := stat(name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	dir := err == nil && info.IsDir()
	if !dir && len(o.sources) > 1 {
		return false, fmt.Errorf("copy requires a destination directory")
	}
	return dir, nil
}

// Resolve all paths and open local sources before handing the batch to execution.
// The caller owns cleanup, even if preparation fails partway through.
func prepareCopyBatch(client *copyfs.Client, o copyOptions, items []fileCopy) error {
	targetStat, targetLstat := os.Stat, os.Lstat
	join := filepath.Join
	if o.upload {
		targetStat, targetLstat = client.Stat, client.Lstat
		join = path.Join
	}

	targetDir, err := o.destinationIsDir(o.target.path, targetStat)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for i, source := range o.sources {
		item := &items[i]
		item.source = source.path
		var name string
		if o.upload {
			item.opened, err = copyfs.OpenSource(source.path)
			if err != nil {
				return err
			}
			name = item.opened.Name()
		} else {
			size, err := client.RegularFileSize(source.path)
			if err != nil {
				return err
			}
			name, item.downloadSize = path.Base(source.path), size
			if err := files.ValidateName(name); err != nil {
				return err
			}
		}
		target := o.target.path
		if targetDir {
			target = join(target, name)
		}
		if o.upload {
			if err := files.ValidateName(path.Base(target)); err != nil {
				return err
			}
		}
		if err := copyfs.CheckTarget(target, targetLstat); err != nil {
			return err
		}
		if seen[target] {
			return fmt.Errorf("duplicate destination: %s", target)
		}
		seen[target] = true
		item.target = target
	}
	return nil
}
