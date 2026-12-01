package archivefs

import (
	"errors"
	"io"
	"testing"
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
