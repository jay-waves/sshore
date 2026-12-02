// Package copyfs transfers approved files through SFTP and stages new files
// for verified, no-overwrite publication.
package copyfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"sync/atomic"
	"time"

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

// Client exposes the filesystem operations used by copy and browsing.
type Client struct {
	client *sftp.Client
	stream io.ReadWriteCloser
}

// OpenClient takes ownership of the stream, including on handshake failure.
func OpenClient(ctx context.Context, stream io.ReadWriteCloser) (*Client, error) {
	wire := files.NewSFTPWire(stream, false)
	client, err := sftp.NewClientPipe(ctx, wire, wire,
		sftp.WithMaxInflight(files.CopyMaxInflight), sftp.WithMaxDataLength(files.SFTPDataLength), sftp.WithEndMarkers())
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

func (c *Client) Wait() error { return c.client.Wait() }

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

// ReadDir reads one directory for the remote picker. A positive count limits the read.
func (c *Client) ReadDir(ctx context.Context, name string, count int) ([]fs.DirEntry, error) {
	if count <= 0 {
		return c.client.ReadDirContext(ctx, name)
	}
	dir, err := c.client.OpenDir(name)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return dir.ReadDirContext(ctx, count)
}

// UploadFile transfers the file already opened by OpenSource.
func (c *Client) UploadFile(source *Source, target string, modified time.Time, progress *atomic.Int64) error {
	if !modified.IsZero() {
		info, err := source.file.Stat()
		if err != nil {
			return err
		}
		if info.Size() != source.size || !info.ModTime().Equal(modified) {
			return fmt.Errorf("source metadata changed")
		}
	}
	return c.uploadReader(source.file, target, source.size, modified, progress)
}

// UploadStream transfers input with an unknown size.
func (c *Client) UploadStream(source io.Reader, target string, progress *atomic.Int64) error {
	return c.UploadReader(source, target, -1, progress)
}

// A negative size denotes stdin: count bytes until EOF, then verify that count
// and digest before publishing. File sources still require their declared size.
func (c *Client) UploadReader(source io.Reader, target string, size int64, progress *atomic.Int64) error {
	return c.uploadReader(source, target, size, time.Time{}, progress)
}

func (c *Client) uploadReader(source io.Reader, target string, size int64, modified time.Time, progress *atomic.Int64) (err error) {
	if !modified.IsZero() && (modified.Unix() < 0 || modified.Unix() > math.MaxUint32) {
		return fmt.Errorf("file modification time outside SFTP v3 range: %s", modified)
	}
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
	input := source
	if size >= 0 {
		input = io.LimitReader(source, size)
	}
	// ReadFrom can send the final payload bytes and their digest in one WRITE.
	trailer := uploadDigest{Hash: sha256.New()}
	n, err := remote.ReadFrom(io.MultiReader(io.TeeReader(input, trailer.Hash), &trailer))
	if err == nil && trailer.bytes == nil {
		err = io.ErrUnexpectedEOF
	}
	if err == nil && size >= 0 {
		err = checkCopySize(source, n-sha256.Size, size)
	}
	if err == nil && !modified.IsZero() {
		err = remote.Chtimes(modified, modified)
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

type uploadDigest struct {
	hash.Hash
	bytes *bytes.Reader
}

func (d *uploadDigest) Read(p []byte) (int, error) {
	if d.bytes == nil {
		d.bytes = bytes.NewReader(d.Sum(nil))
	}
	return d.bytes.Read(p)
}

func (c *Client) DownloadFile(ctx context.Context, source, target string, size int64, modified time.Time, progress *atomic.Int64) error {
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
	if err = c.downloadTo(source, receiver, size, modified, progress); err != nil {
		return err
	}
	if !modified.IsZero() {
		if err := setCopyTime(receiver, modified); err != nil {
			return err
		}
	}
	return publishStagedCopy(ctx, receiver, size, func() error { return os.Link(receiver.Name(), target) })
}

func (c *Client) DownloadTo(source string, target io.Writer, size int64, progress *atomic.Int64) error {
	return c.downloadTo(source, target, size, time.Time{}, progress)
}

func (c *Client) downloadTo(source string, target io.Writer, size int64, modified time.Time, progress *atomic.Int64) error {
	sourceFile, info, err := c.client.OpenWithStat(source)
	if err != nil {
		return err
	}
	defer sourceFile.Close()
	if !info.Mode().IsRegular() || info.Size() != size || !modified.IsZero() && !info.ModTime().Equal(modified) {
		return fmt.Errorf("source metadata changed")
	}
	return copySFTPExact(target, sourceFile, size, progress)
}

// Probe one byte beyond a small file to detect growth in the same READ.
// Large files stream through WriteTo to keep the SFTP pipeline full.
func copySFTPExact(dst io.Writer, src *sftp.File, size int64, progress *atomic.Int64) error {
	if size < 0 {
		return fmt.Errorf("invalid file size")
	}
	writer := &exactCopyWriter{Writer: dst, remaining: size, progress: progress}
	if size < files.SFTPDataLength {
		buf := make([]byte, size+1)
		n, err := src.ReadAt(buf, 0)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if int64(n) != size {
			return errCopySizeChanged
		}
		_, err = writer.Write(buf[:n])
		return err
	}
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

func (c *Client) SameFileContents(ctx context.Context, local, remote string, remoteSize int64) (bool, error) {
	source, err := OpenSource(local)
	if err != nil {
		return false, err
	}
	defer source.Close()
	if source.size != remoteSize {
		return false, nil
	}
	digest, err := fileDigest(ctx, source.file)
	if err != nil {
		return false, err
	}
	return c.client.MatchSHA256(ctx, remote, digest)
}
