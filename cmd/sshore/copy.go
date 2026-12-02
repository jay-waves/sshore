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
	"time"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/termui"
)

func executeCopyCommand(o copyOptions) (int, error) {
	ctx := context.Background()
	// A blocking stdin read can outlive cancellation. On a stream upload,
	// SIGINT exits the process and the receiver discards the partial file.
	if !o.sources[0].stream {
		var cancel context.CancelFunc
		ctx, cancel = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer cancel()
	}
	route := options{host: o.host, ssh: o.ssh}
	request := remoteServiceRequest{Operation: "cp-agent"}
	if o.sameMachine {
		if o.host != "" || o.target.stream {
			return runNativeCopy(ctx, o, route)
		}
		target, err := sys.Abs(mountPath(o.target.path))
		if err != nil {
			return 1, err
		}
		mount, err := lookupMountedPath(ctx, target)
		if errors.Is(err, errNoRunningMount) {
			return runNativeCopy(ctx, o, route)
		}
		if err != nil {
			return 1, err
		}
		if len(sshio.WithoutDiagnostics(o.ssh)) != 0 {
			return 2, usage("mounted copies use the mount's SSH route")
		}
		if mount.ReadOnly {
			return 1, fmt.Errorf("mount is read-only: %s", cleanText(target))
		}
		route.host, route.sshDirectory, route.mountDestination = mount.Host, mount.SSHDirectory, &mount.Destination
		route.ssh = append(route.ssh, mount.SSH...)
		request.Operation = "mounted-copy"
		request.Directory = mount.Root
		o.target.path = path.Join("/", mount.Relative)
		o.upload = true
	}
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
	err = withRemoteFiles(ctx, route, request, func(client *copyfs.Client, setup message) error {
		remoteHome := setup.HomeDirectory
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
		if o.sources[0].stream || o.target.stream {
			return executeStreamCopy(client, o, os.Stdin, os.Stdout)
		}
		return executeCopy(ctx, client, o)
	})
	if err != nil {
		return 1, err
	}
	return 0, nil
}

func withRemoteFiles(ctx context.Context, route options, request remoteServiceRequest, run func(*copyfs.Client, message) error) error {
	const codec = files.SnappyFramed
	request.Compression = codec
	stream, err := startHostService(ctx, route, request)
	if err != nil {
		return err
	}
	defer stream.CloseAndWait()
	reply, err := negotiateSetup(stream, nil)
	if err != nil {
		return err
	}
	if err := checkPeerVersion(reply.SoftwareVersion, "file service"); err != nil {
		return err
	}
	if reply.Compression != codec {
		return fmt.Errorf("file service did not negotiate requested compression %q", codec)
	}
	return withCopyClient(ctx, files.SFTPStream(stream, true), func(client *copyfs.Client) error { return run(client, reply) })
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
	modified       time.Time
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
	label := "Download " + name
	if f.opened != nil {
		label = "Upload " + f.opened.Name()
	} else if name == "" {
		label = "Download " + path.Base(f.source)
	}
	return termui.RunProgress(os.Stderr, label, f.size(), func(progress *atomic.Int64) error {
		return f.transferData(ctx, client, progress)
	})
}

func (f fileCopy) transferData(ctx context.Context, client *copyfs.Client, progress *atomic.Int64) error {
	if f.opened != nil {
		return client.UploadFile(f.opened, f.target, f.modified, progress)
	}
	return client.DownloadFile(ctx, f.source, f.target, f.size(), f.modified, progress)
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
	if o.recursive {
		return executeRecursiveCopy(ctx, client, o, false)
	}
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
