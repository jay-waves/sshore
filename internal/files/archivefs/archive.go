// Package archivefs browses ordinary files in read-only archives without extracting a tree.
package archivefs

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/files/dirlist"
)

func format(name string) string {
	name = strings.ToLower(name)
	for _, suffix := range []string{".tar.gzip", ".tar.gz", ".tgz", ".zip", ".tar", ".gzip", ".gz"} {
		if strings.HasSuffix(name, suffix) {
			return suffix
		}
	}
	return ""
}

func Supported(name string) bool { return format(name) != "" }

type Member struct {
	Size int64 // -1 for a gzip stream whose uncompressed size is unknown.
	Open func() (io.ReadCloser, error)
}

type Archive struct {
	dirs    map[string][]dirlist.Entry
	members map[string]Member
}

func (a *Archive) ReadDir(dir string) ([]dirlist.Entry, error) {
	if entries, ok := a.dirs[dir]; ok {
		return entries, nil
	}
	return nil, fs.ErrNotExist
}

func (a *Archive) Member(name string) (Member, error) {
	if m, ok := a.members[name]; ok {
		return m, nil
	}
	return Member{}, fs.ErrNotExist
}

// Index keys are validated slash paths. Their parent and base are slices of the key.
func splitMember(name string) (parent, base string) {
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		return name[:i], name[i+1:]
	}
	return ".", name
}

func (a *Archive) add(name string, dir bool, member Member, modified time.Time, implicit map[string]int) error {
	name = strings.TrimPrefix(strings.TrimSuffix(name, "/"), "./")
	if name == "." || name == "" {
		return nil
	}
	if len(name) > 4096 || !fs.ValidPath(name) || strings.ContainsAny(name, "\\\x00") {
		return fmt.Errorf("invalid archive path %q", name)
	}
	if _, exists := a.dirs[name]; exists {
		if !dir {
			return fmt.Errorf("conflicting archive path %q", name)
		}
		if n, found := implicit[name]; found {
			parent, _ := splitMember(name)
			a.dirs[parent][n].ModTime = modified
			delete(implicit, name)
		}
		return nil
	}
	// Archives can omit directory headers. Stop at the first indexed parent so
	// siblings reuse the index even when their shared path is many levels deep.
	missing := []string{name}
	for parent, _ := splitMember(name); ; parent, _ = splitMember(parent) {
		if _, exists := a.dirs[parent]; exists {
			break
		}
		missing = append(missing, parent)
	}
	for i, child := range slices.Backward(missing) {
		if _, exists := a.members[child]; exists {
			return fmt.Errorf("conflicting archive path %q", child)
		}
		if len(a.dirs)+len(a.members) >= 250_000 {
			return fmt.Errorf("archive directory index exceeds 250000 entries")
		}
		parent, base := splitMember(child)
		entry := dirlist.Entry{Name: base, IsDir: i != 0 || dir}
		if i == 0 {
			entry.ModTime = modified
		} else {
			implicit[child] = len(a.dirs[parent])
		}
		a.dirs[parent] = append(a.dirs[parent], entry)
		if entry.IsDir {
			a.dirs[child] = nil
		} else {
			a.members[child] = member
		}
	}
	return nil
}

type contextReaderAt struct {
	ctx    context.Context
	source io.ReaderAt
}

func (r contextReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.source.ReadAt(p, off)
}

func Index(ctx context.Context, name string, source io.ReaderAt, size int64) (*Archive, error) {
	a := &Archive{dirs: map[string][]dirlist.Entry{".": nil}, members: make(map[string]Member)}
	implicit := make(map[string]int)
	r := contextReaderAt{ctx, source}
	section := func() *io.SectionReader { return io.NewSectionReader(r, 0, size) }
	unzip := func() (io.ReadCloser, error) {
		// Batch sequential reads so gzip doesn't incur a remote round trip for every 4 KiB.
		input := bufio.NewReaderSize(section(), int(min(size, 128<<10)))
		return gzip.NewReader(input)
	}
	kind := format(name)
	switch kind {
	case ".zip":
		z, err := zip.NewReader(r, size)
		if err != nil {
			return nil, err
		}
		for _, f := range z.File {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			mode := f.Mode()
			if !mode.IsRegular() && !mode.IsDir() {
				continue
			}
			if err := a.add(f.Name, mode.IsDir(), Member{f.FileInfo().Size(), f.Open}, f.Modified, implicit); err != nil {
				return nil, err
			}
		}
	case ".gz", ".gzip":
		header, err := gzip.NewReader(section())
		if err != nil {
			return nil, err
		}
		header.Close()
		member := strings.TrimSuffix(path.Base(name), path.Ext(name))
		if member == "" {
			member = "content"
		}
		if err := a.add(member, false, Member{-1, unzip}, header.ModTime, implicit); err != nil {
			return nil, err
		}
	case ".tar", ".tgz", ".tar.gz", ".tar.gzip":
		openStream := func() (io.ReadCloser, error) {
			if kind == ".tar" {
				return io.NopCloser(section()), nil
			}
			return unzip()
		}
		var raw *io.SectionReader
		var input io.Reader
		if kind == ".tar" {
			headers := &tarIndexSource{source: io.NewSectionReader(source, 0, size)}
			raw = io.NewSectionReader(contextReaderAt{ctx, headers}, 0, size)
			input = raw
		} else {
			gz, err := unzip()
			if err != nil {
				return nil, err
			}
			defer gz.Close()
			input = gz
		}
		tr := tar.NewReader(input)
		for ordinal := 0; ; ordinal++ {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir {
				continue
			}
			member := Member{Size: h.Size, Open: func() (io.ReadCloser, error) { return openTarMember(openStream, ordinal) }}
			if kind == ".tar" && !hasSparsePAX(h) {
				offset, _ := raw.Seek(0, io.SeekCurrent)
				if h.Size > size-offset {
					return nil, io.ErrUnexpectedEOF
				}
				member.Open = func() (io.ReadCloser, error) { return io.NopCloser(io.NewSectionReader(r, offset, h.Size)), nil }
			}
			if err := a.add(h.Name, h.Typeflag == tar.TypeDir, member, h.ModTime, implicit); err != nil {
				return nil, err
			}
		}
	default:
		return nil, fmt.Errorf("unsupported archive %q", name)
	}
	return a, nil
}

// GNU sparse members need tar.Reader to reconstruct holes in their contents.
func hasSparsePAX(h *tar.Header) bool {
	for key := range h.PAXRecords {
		if strings.HasPrefix(key, "GNU.sparse.") {
			return true
		}
	}
	return false
}

func openTarMember(open func() (io.ReadCloser, error), ordinal int) (io.ReadCloser, error) {
	stream, err := open()
	if err != nil {
		return nil, err
	}
	reader := tar.NewReader(stream)
	for i := 0; i <= ordinal; i++ {
		if _, err := reader.Next(); err != nil {
			stream.Close()
			return nil, err
		}
	}
	return struct {
		io.Reader
		io.Closer
	}{reader, stream}, nil
}

const PreviewLimit int64 = 128 << 20

var ErrPreviewLimit = errors.New("file exceeds the 128 MiB open limit")

// Preview writes at most PreviewLimit bytes, including streams with an unknown size.
func (m Member) Preview(dst io.Writer) (int64, error) {
	if m.Size > PreviewLimit {
		return 0, ErrPreviewLimit
	}
	r, err := m.Open()
	if err != nil {
		return 0, err
	}
	defer r.Close()
	n, err := io.Copy(dst, io.LimitReader(r, PreviewLimit))
	if err != nil || n < PreviewLimit {
		return n, err
	}
	var extra [1]byte
	if _, err = io.ReadFull(r, extra[:]); err == io.EOF {
		return n, nil
	}
	if err != nil {
		return n, err
	}
	return n, ErrPreviewLimit
}
