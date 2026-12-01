// Package copyfs transfers approved files through SFTP and stages new files
// for verified, no-overwrite publication.
package copyfs

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sync/atomic"

	"github.com/jay-waves/sshore/internal/files"
	sftp "github.com/pkg/sftp/v2"
)

var errCopySizeChanged = errors.New("source size changed")

// Read exactly the declared size and reject growth without size+1 overflow.
func CopyExactSize(dst io.Writer, src io.Reader, size int64) error {
	if size < 0 {
		return fmt.Errorf("invalid file size")
	}
	n, err := io.Copy(dst, io.LimitReader(src, size))
	if err != nil {
		return err
	}
	return checkCopySize(src, n, size)
}

func checkCopySize(src io.Reader, n, size int64) error {
	if n != size {
		return errCopySizeChanged
	}
	var extra [1]byte
	nread, err := io.ReadFull(src, extra[:])
	if nread != 0 {
		return errCopySizeChanged
	}
	if err != io.EOF {
		return err
	}
	return nil
}

const (
	sftpCopyConcurrency = 64
	sftpCopyDataLength  = 64 << 10
)

// Client exposes the filesystem operations used by copy and browsing.
type Client struct {
	client *sftp.Client
	stream io.ReadWriteCloser
}

// OpenClient takes ownership of the stream, including on handshake failure.
func OpenClient(ctx context.Context, stream io.ReadWriteCloser) (*Client, error) {
	wire := files.NewSFTPWire(stream, false)
	client, err := sftp.NewClientPipe(ctx, wire, wire,
		sftp.WithMaxInflight(sftpCopyConcurrency), sftp.WithMaxDataLength(sftpCopyDataLength))
	if err != nil {
		_ = stream.Close()
		return nil, err
	}
	return &Client{client: client, stream: stream}, nil
}

func (c *Client) Close() error {
	// Closing the transport releases blocked writes before SFTP takes its send lock.
	err := c.stream.Close()
	_ = c.client.Close()
	return err
}

func (c *Client) Stat(name string) (fs.FileInfo, error)  { return c.client.Stat(name) }
func (c *Client) Lstat(name string) (fs.FileInfo, error) { return c.client.LStat(name) }
func (c *Client) Mkdir(name string, mode fs.FileMode) error {
	return c.client.Mkdir(name, mode)
}
func (c *Client) DirFS(name string) fs.FS { return c.client.DirFS(name) }

// RegularFileSize checks the named entry without following symlinks.
func (c *Client) RegularFileSize(name string) (int64, error) {
	info, err := c.Lstat(name)
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("only ordinary files are supported")
	}
	return info.Size(), nil
}

// ReadDir reads one directory for the remote picker.
func (c *Client) ReadDir(ctx context.Context, name string) ([]fs.DirEntry, error) {
	return c.client.ReadDirContext(ctx, name)
}

// UploadFile transfers the file already opened by OpenSource.
func (c *Client) UploadFile(source *Source, target string, progress *atomic.Int64) error {
	return c.UploadReader(source.file, target, source.size, progress)
}

// UploadStream transfers input with an unknown size.
func (c *Client) UploadStream(source io.Reader, target string, progress *atomic.Int64) error {
	return c.UploadReader(source, target, -1, progress)
}

// A negative size denotes stdin: count bytes until EOF, then verify that count
// and digest before publishing. File sources still require their declared size.
func (c *Client) UploadReader(source io.Reader, target string, size int64, progress *atomic.Int64) (err error) {
	source = CountReads(source, progress)
	temporary := path.Join(path.Dir(target), copyTempName())
	remote, err := c.client.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() {
		// A successful Link transfers cleanup to the receiver. On failure it
		// may still own the temporary pathname, so ask it to discard again.
		if err != nil {
			_ = c.client.RemoveFile(temporary)
		}
	}()
	digest := sha256.New()
	input := source
	if size >= 0 {
		input = io.LimitReader(source, size)
	}
	// Hash in source order; only the private temporary file receives concurrent writes.
	n, err := remote.ReadFrom(io.TeeReader(input, digest))
	if err == nil && size >= 0 {
		err = checkCopySize(source, n, size)
	}
	if err == nil {
		_, err = remote.WriteAt(digest.Sum(nil), n)
	}
	closeErr := remote.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = c.client.Link(temporary, target); err != nil {
		return fmt.Errorf("publish file without overwriting: %w", err)
	}
	return nil
}

func (c *Client) DownloadFile(ctx context.Context, source, target string, size int64, progress *atomic.Int64) error {
	if size < 0 {
		return fmt.Errorf("invalid file size")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	receiver, err := stageCopyFile(target)
	if err != nil {
		return err
	}
	defer discardCopyFile(receiver, receiver.Name(), os.Remove)
	if err = c.DownloadTo(source, receiver, size, progress); err != nil {
		return err
	}
	return publishStagedCopy(ctx, receiver, size, func() error { return os.Link(receiver.Name(), target) })
}

func (c *Client) DownloadTo(source string, target io.Writer, size int64, progress *atomic.Int64) error {
	sourceFile, info, err := c.client.OpenWithStat(source)
	if err != nil {
		return err
	}
	defer sourceFile.Close()
	if !info.Mode().IsRegular() || info.Size() != size {
		return fmt.Errorf("source metadata changed")
	}
	return copySFTPExact(target, sourceFile, size, progress)
}

// Keep WriteTo visible so pkg/sftp pipelines reads, while bounding output even
// if the source grows after its metadata was checked. WriteTo drains its workers
// before returning; the destination and digest are written in file order.
func copySFTPExact(dst io.Writer, src *sftp.File, size int64, progress *atomic.Int64) error {
	if size < 0 {
		return fmt.Errorf("invalid file size")
	}
	writer := &exactCopyWriter{Writer: dst, remaining: size, progress: progress}
	if _, err := src.WriteTo(writer); err != nil {
		return err
	}
	if writer.remaining != 0 {
		return errCopySizeChanged
	}
	return nil
}

type exactCopyWriter struct {
	io.Writer
	remaining int64
	progress  *atomic.Int64
}

func (w *exactCopyWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		return 0, errCopySizeChanged
	}
	n, err := w.Writer.Write(p)
	w.remaining -= int64(n)
	if w.progress != nil {
		w.progress.Add(int64(n))
	}
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

type progressReader struct {
	io.Reader
	count *atomic.Int64
}

// CountReads updates count as the transfer consumes bytes from source.
func CountReads(source io.Reader, count *atomic.Int64) io.Reader {
	if count == nil {
		return source
	}
	return progressReader{source, count}
}

func (r progressReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.count.Add(int64(n))
	return n, err
}

// OpenRead obtains the size from the same handle used for subsequent reads.
func (c *Client) OpenRead(name string) (files.ReadFile, int64, error) {
	f, info, err := c.client.OpenWithStat(name)
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, 0, fmt.Errorf("archive must be an ordinary file")
	}
	return f, info.Size(), nil
}

func (c *Client) Rename(old, new string) error { return c.client.Rename(old, new) }
