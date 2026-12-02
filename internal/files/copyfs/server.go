package copyfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/zipfs"
	sftp "github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
	"github.com/pkg/sftp/v2/encoding/ssh/filexfer/openssh"
	"github.com/pkg/sftp/v2/localfs"
)

// Server serves one copy stream. A grant exposes one source, target or directory
// tree. Closing the stream discards unfinished uploads.
type Server struct {
	sftp.UnimplementedServerHandler
	directories localfs.ServerHandler
	nextHandle  uint64
	source      *Source
	target      string
	size        int64
	direct      bool
	root        *os.Root
	writeTree   bool
	uploads     map[string]*copyUpload
	ctx         context.Context
}

func (f *Server) OpenDir(ctx context.Context, req *sshfx.OpenDirPacket) (sftp.DirHandler, error) {
	if f.root != nil && !f.writeTree {
		file, err := f.openTreeEntry(treePath(req.Path), true)
		if err != nil {
			return nil, err
		}
		return copyDir{DirHandler: &localfs.File{File: file}, handle: f.allocateHandle()}, nil
	}
	if !f.direct {
		return nil, os.ErrPermission
	}
	native, err := f.resolve(req.Path)
	if err != nil {
		return nil, err
	}
	wire, err := localfs.EncodePath(native)
	if err != nil {
		return nil, err
	}
	dir, err := f.directories.OpenDir(ctx, &sshfx.OpenDirPacket{Path: wire})
	if err != nil {
		return nil, err
	}
	return copyDir{DirHandler: dir, handle: f.allocateHandle()}, nil
}

type copyDir struct {
	sftp.DirHandler
	handle string
}

func (d copyDir) Handle() string { return d.handle }

type copyUpload struct {
	modified time.Time
	size     int64
	limit    int64
	file     *os.File
	temp     string
	state    uploadState
}

type uploadState uint8

const (
	uploadWriting uploadState = iota
	uploadSealed
	uploadDiscarding
)

// Paths on approved streams are virtual. Direct copies use the remote working directory.
func (f *Server) resolve(name string) (string, error) {
	if f.root != nil {
		return treePath(name), nil
	}
	if f.direct {
		native, err := f.directories.LocalPath(name)
		if err != nil {
			return "", err
		}
		return filepath.Clean(native), nil
	}
	return path.Join("/", name), nil
}

func (f *Server) Open(_ context.Context, req *sshfx.OpenPacket) (sftp.FileHandler, error) {
	name, err := f.resolve(req.Filename)
	if err != nil {
		return nil, err
	}
	flags := req.PFlags
	if flags == sshfx.FlagRead {
		if f.root != nil && !f.writeTree {
			file, err := f.openTreeEntry(name, false)
			if err != nil {
				return nil, err
			}
			return f.newHandle(file, nil, true), nil
		}
		if f.direct {
			source, err := OpenSource(name)
			if err != nil {
				return nil, err
			}
			return f.newHandle(source.file, nil, true), nil
		}
		if name == "/source" && f.source != nil {
			info, err := f.source.file.Stat()
			if err != nil {
				return nil, err
			}
			if info.Size() != f.source.size {
				return nil, fmt.Errorf("source metadata changed")
			}
			return f.newHandle(f.source.file, nil, false), nil
		}
	}
	const required = sshfx.FlagWrite | sshfx.FlagCreate | sshfx.FlagExclusive
	if f.uploads == nil || flags&required != required || flags&^uint32(required|sshfx.FlagTruncate) != 0 {
		return nil, os.ErrPermission
	}
	target, size := f.target, f.size
	if f.direct || f.writeTree {
		if name == "" || len(f.uploads) >= 32 || f.uploads[name] != nil || !strings.HasPrefix(filepath.Base(name), ".sshore-") {
			return nil, os.ErrPermission
		}
		target, size = name, -1
	} else if target == "" || size < 0 || len(f.uploads) != 0 || !strings.HasPrefix(name, "/.sshore-") || strings.Contains(name[1:], "/") {
		return nil, os.ErrPermission
	}
	limit := int64(math.MaxInt64)
	if size >= 0 {
		if size > math.MaxInt64-sha256.Size {
			return nil, fmt.Errorf("approved upload is too large")
		}
		limit = size + sha256.Size
	}
	file, temp, err := f.stageUpload(target)
	if err != nil {
		return nil, err
	}
	upload := &copyUpload{size: size, limit: limit, file: file, temp: temp}
	f.uploads[name] = upload
	return f.newHandle(file, upload, false), nil
}

func fileDigest(ctx context.Context, file *os.File) ([sha256.Size]byte, error) {
	info, err := file.Stat()
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	hash := sha256.New()
	if err := CopyExactSize(copyContextWriter{ctx, hash}, file, info.Size()); err != nil {
		return [sha256.Size]byte{}, err
	}
	return [sha256.Size]byte(hash.Sum(nil)), nil
}

func (f *Server) matchSHA256(_ context.Context, path string, expected [sha256.Size]byte) (bool, error) {
	name, err := f.resolve(path)
	if err != nil {
		return false, err
	}
	var file *os.File
	if f.root != nil {
		file, err = f.openTreeEntry(name, false)
	} else {
		source, openErr := OpenSource(name)
		if openErr != nil {
			return false, openErr
		}
		file = source.file
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	digest, err := fileDigest(f.ctx, file)
	return digest == expected, err
}

func (f *Server) stageUpload(target string) (*os.File, string, error) {
	if f.writeTree {
		temp := filepath.Join(filepath.Dir(target), copyTempName())
		file, err := f.root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		return file, temp, err
	}
	file, err := stageCopyFile(target)
	if err != nil {
		return nil, "", err
	}
	return file, file.Name(), nil
}

func (f *Server) Mkdir(_ context.Context, req *sshfx.MkdirPacket) error {
	if f.writeTree {
		name := treePath(req.Path)
		return f.root.Mkdir(name, 0755)
	}
	if !f.direct {
		return os.ErrPermission
	}
	name, err := f.resolve(req.Path)
	if err != nil {
		return err
	}
	if err := files.ValidateName(filepath.Base(name)); err != nil {
		return err
	}
	return os.Mkdir(name, 0755)
}

func (f *Server) Remove(_ context.Context, req *sshfx.RemovePacket) error {
	name, err := f.resolve(req.Path)
	if err != nil {
		return err
	}
	upload := f.uploads[name]
	if upload == nil {
		return os.ErrPermission
	}
	return f.discardUpload(name, upload)
}

func (f *Server) Hardlink(_ context.Context, req *openssh.HardlinkExtendedPacket) error {
	name, err := f.resolve(req.OldPath)
	if err != nil {
		return err
	}
	destination, err := f.resolve(req.NewPath)
	if err != nil {
		return err
	}
	upload := f.uploads[name]
	if upload == nil || upload.state != uploadSealed {
		return os.ErrPermission
	}
	target := f.target
	link := os.Link
	if f.writeTree {
		link = f.root.Link
	}
	if f.direct || f.writeTree {
		if filepath.Dir(destination) != filepath.Dir(upload.temp) {
			return os.ErrPermission
		}
		if err := files.ValidateName(filepath.Base(destination)); err != nil {
			return err
		}
		target = destination
	} else if destination != "/target" {
		return os.ErrPermission
	}
	if err := upload.verify(f.ctx); err != nil {
		return err
	}
	defer f.discardUpload(name, upload)
	return publishStagedCopy(f.ctx, upload.file, upload.size, func() error { return link(upload.temp, target) })
}

func (f *Server) discardUpload(name string, upload *copyUpload) error {
	upload.state = uploadDiscarding
	if upload.file != nil {
		remove := os.Remove
		if f.writeTree {
			remove = f.root.Remove
		}
		if err := discardCopyFile(upload.file, upload.temp, remove); err != nil {
			return err
		}
		upload.file = nil
	}
	if f.direct || f.writeTree {
		delete(f.uploads, name)
	}
	return nil
}

func (f *Server) Stat(_ context.Context, req *sshfx.StatPacket) (*sshfx.Attributes, error) {
	return copyAttributes(f.stat(req.Path, false))
}

func (f *Server) LStat(_ context.Context, req *sshfx.LStatPacket) (*sshfx.Attributes, error) {
	if !f.direct && f.root == nil {
		return nil, os.ErrPermission
	}
	return copyAttributes(f.stat(req.Path, true))
}

func (f *Server) stat(path string, lstat bool) (os.FileInfo, error) {
	name, err := f.resolve(path)
	if err != nil {
		return nil, err
	}
	if upload := f.uploads[name]; upload != nil {
		if upload.state == uploadDiscarding {
			return nil, os.ErrNotExist
		}
		return upload.file.Stat()
	}
	if f.root != nil {
		return f.root.Lstat(name)
	}
	if f.direct {
		if lstat {
			return os.Lstat(name)
		}
		return os.Stat(name)
	}
	switch name {
	case "/source":
		if f.source != nil {
			return f.source.file.Stat()
		}
	case "/target":
		if f.target != "" {
			return os.Lstat(f.target)
		}
	}
	return nil, os.ErrPermission
}

func copyAttributes(info os.FileInfo, err error) (*sshfx.Attributes, error) {
	if err != nil {
		return nil, err
	}
	var attrs sshfx.Attributes
	seconds := uint32(info.ModTime().Unix())
	attrs.SetACModTime(seconds, seconds)
	attrs.SetSize(uint64(info.Size()))
	attrs.SetPermissions(sshfx.FromGoFileMode(info.Mode()))
	return &attrs, nil
}

type copyFile struct {
	file   *os.File
	handle string
	upload *copyUpload
	owned  bool
}

func (f *Server) newHandle(file *os.File, upload *copyUpload, owned bool) *copyFile {
	return &copyFile{file: file, handle: f.allocateHandle(), upload: upload, owned: owned}
}

func (f *Server) allocateHandle() string {
	f.nextHandle++
	return strconv.FormatUint(f.nextHandle, 10)
}

func (f *copyFile) Name() string                     { return f.file.Name() }
func (f *copyFile) Handle() string                   { return f.handle }
func (f *copyFile) Stat() (*sshfx.Attributes, error) { return copyAttributes(f.file.Stat()) }
func (f *copyFile) ReadAt(p []byte, off int64) (int, error) {
	if f.upload != nil {
		return 0, os.ErrPermission
	}
	return f.file.ReadAt(p, off)
}
func (f *copyFile) WriteAt(p []byte, off int64) (int, error) {
	u := f.upload
	if u == nil || u.state != uploadWriting || off < 0 || off > u.limit || int64(len(p)) > u.limit-off {
		return 0, os.ErrPermission
	}
	return f.file.WriteAt(p, off)
}
func (f *copyFile) SetStat(attrs *sshfx.Attributes) error {
	if f.upload == nil || f.upload.state != uploadWriting || !attrs.HasACModTime() || attrs.HasSize() || attrs.HasPermissions() || attrs.HasUserGroup() || attrs.HasExtended() {
		return os.ErrPermission
	}
	_, seconds := attrs.GetACModTime()
	f.upload.modified = time.Unix(int64(seconds), 0)
	return nil
}
func (f *copyFile) Sync() error { return os.ErrPermission }
func (f *copyFile) Close() error {
	if f.upload != nil && f.upload.state == uploadWriting {
		f.upload.state = uploadSealed
	}
	if f.owned {
		return f.file.Close()
	}
	return nil
}

var verifyBuffers = sync.Pool{New: func() any { return new([32 << 10]byte) }}

// The final 32 bytes carry the sender's SHA-256. Verify the sealed payload
// on the receiving host, then strip the digest before publication.
func (u *copyUpload) verify(ctx context.Context) error {
	info, err := u.file.Stat()
	if err != nil {
		return err
	}
	size := info.Size() - sha256.Size
	if size < 0 || u.size >= 0 && size != u.size {
		return fmt.Errorf("uploaded size mismatch")
	}
	var expected [sha256.Size]byte
	if _, err := u.file.ReadAt(expected[:], size); err != nil {
		return err
	}
	digest := sha256.New()
	reader := io.NewSectionReader(u.file, 0, size)
	buf := verifyBuffers.Get().(*[32 << 10]byte)
	n, err := io.CopyBuffer(copyContextWriter{ctx, digest}, reader, buf[:])
	verifyBuffers.Put(buf)
	if err != nil {
		return err
	}
	if n != size || !bytes.Equal(digest.Sum(nil), expected[:]) {
		return fmt.Errorf("uploaded content verification failed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := u.file.Truncate(size); err != nil {
		return err
	}
	if !u.modified.IsZero() {
		if err := setCopyTime(u.file, u.modified); err != nil {
			return err
		}
	}
	u.size = size
	return nil
}

type copyContextWriter struct {
	ctx context.Context
	io.Writer
}

func (w copyContextWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.Writer.Write(p)
}

func Serve(conn io.ReadWriteCloser) error {
	backend := &Server{direct: true, uploads: make(map[string]*copyUpload)}
	defer backend.Close()
	return backend.Serve(conn)
}

// The browser exposes directory entries and read-only handles to supported
// archives. All other SFTP operations inherit the unsupported handler.
type browserFilesystem struct {
	sftp.UnimplementedServerHandler
	files Server
}

func (b *browserFilesystem) OpenDir(ctx context.Context, req *sshfx.OpenDirPacket) (sftp.DirHandler, error) {
	return b.files.OpenDir(ctx, req)
}

func (b *browserFilesystem) Open(ctx context.Context, req *sshfx.OpenPacket) (sftp.FileHandler, error) {
	if req.PFlags != sshfx.FlagRead || !zipfs.Supported(req.Filename) {
		return nil, os.ErrPermission
	}
	return b.files.Open(ctx, req)
}

func ServeBrowser(conn io.ReadWriteCloser) error {
	defer conn.Close()
	backend := &browserFilesystem{files: Server{direct: true}}
	srv := sftp.Server{Handler: backend, MaxDataLength: files.SFTPDataLength, EnableEndMarkers: true, EnableOpenStat: true}
	return srv.Serve(conn)
}

func (backend *Server) Serve(conn io.ReadWriteCloser) error {
	defer conn.Close()
	if backend.direct {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		backend.directories.WorkDir, err = localfs.EncodePath(cwd)
		if err != nil {
			return err
		}
	}
	// Read transport input independently so a disconnect cancels verification
	// while the server is processing a request.
	input, writer := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	backend.ctx = ctx
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := io.Copy(writer, conn)
		cancel()
		_ = writer.CloseWithError(err)
	}()
	defer func() {
		_ = input.Close()
		_ = conn.Close()
		<-done
	}()
	server := sftp.Server{Handler: backend, MaxDataLength: files.SFTPDataLength, EnableOpenStat: true, EnableEndMarkers: true, Debug: io.Discard}
	if backend.direct || backend.root != nil {
		server.MatchSHA256 = backend.matchSHA256
	}
	return server.Serve(copyStream{ReadWriteCloser: conn, input: input})
}

type copyStream struct {
	io.ReadWriteCloser
	input io.Reader
}

func (c copyStream) Read(p []byte) (int, error) { return c.input.Read(p) }

func (c copyStream) WriteSFTPPacket(header, payload []byte) error {
	return sshfx.WritePacketParts(c.ReadWriteCloser, header, payload)
}

// NewSourceServer takes ownership of the opened source.
func NewSourceServer(source *Source) *Server { return &Server{source: source} }
func NewTargetServer(path string, size int64) *Server {
	return &Server{target: path, size: size, uploads: make(map[string]*copyUpload)}
}
func (f *Server) Close() {
	for name, upload := range f.uploads {
		_ = f.discardUpload(name, upload)
	}
	if f.root != nil {
		_ = f.root.Close()
	}
	if f.source != nil {
		f.source.Close()
	}
}
