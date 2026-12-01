package archivefs

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"testing"
	"time"
)

type zeroStream struct{}

func (zeroStream) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// gzip does not provide a reliable decompressed size in advance.
func TestPreviewEnforcesLimitWhileStreaming(t *testing.T) {
	for _, size := range []int64{PreviewLimit, PreviewLimit + 1} {
		member := Member{Size: -1, Open: func() (io.ReadCloser, error) { return io.NopCloser(io.LimitReader(zeroStream{}, size)), nil }}
		n, err := member.Preview(io.Discard)
		if n != PreviewLimit || size == PreviewLimit && err != nil || size > PreviewLimit && !errors.Is(err, ErrPreviewLimit) {
			t.Fatalf("size %d: wrote %d, error %v", size, n, err)
		}
	}
}

type countedArchive struct {
	io.ReaderAt
	bytes int
}

func (r *countedArchive) ReadAt(b []byte, off int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(b, off)
	r.bytes += n
	return n, err
}

func TestTarIndexKeepsMemberOffsetsWhileSkippingLargeBodies(t *testing.T) {
	modified := time.Unix(1510000000, 0)
	entries := []struct {
		name string
		data []byte
	}{
		{"src/early", []byte("first")},
		{"src/large", bytes.Repeat([]byte("payload"), 96<<10)},
		{"src/late", []byte("last")},
	}
	var archive bytes.Buffer
	w := tar.NewWriter(&archive)
	for _, f := range entries {
		if err := w.WriteHeader(&tar.Header{Name: f.name, Size: int64(len(f.data)), Mode: 0600}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(f.data); err != nil {
			t.Fatal(err)
		}
	}
	// A directory header can follow the files that first introduced it.
	if err := w.WriteHeader(&tar.Header{Name: "src/", Typeflag: tar.TypeDir, ModTime: modified}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	source := &countedArchive{ReaderAt: bytes.NewReader(archive.Bytes())}
	index, err := Index(t.Context(), "code.tar", source, int64(archive.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if source.bytes >= len(entries[1].data)/2 {
		t.Fatalf("directory indexing fetched %d bytes across a %d-byte body", source.bytes, len(entries[1].data))
	}
	root, err := index.ReadDir(".")
	if err != nil || len(root) != 1 || root[0].Name != "src" || !root[0].ModTime.Equal(modified) {
		t.Fatalf("directory = %v, error = %v", root, err)
	}
	for _, f := range entries {
		member, err := index.Member(f.name)
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		if _, err := member.Preview(&got); err != nil || !bytes.Equal(got.Bytes(), f.data) {
			t.Fatalf("reading %s at its indexed offset: %v", f.name, err)
		}
	}
}
