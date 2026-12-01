package compression

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"

	"github.com/golang/snappy"
	"github.com/klauspost/compress/s2"
)

// OutputCodec carries literal bytes and independently decodable, bounded
// records. A short prompt takes one write and has no prefix or flush delay.
const OutputCodec = "snappy-output-v1"

const (
	outputBlock = 8192 // the native terminal pump's read size
	escape      = 0xff
	headerSize  = 4
	minSaving   = 8
)

type outputWriter struct {
	out     io.Writer
	scratch []byte
}

func NewOutputWriter(w io.Writer) io.Writer { return &outputWriter{out: w} }

func (w *outputWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := min(len(p), outputBlock)
		record := w.record(p[:n])
		out, err := w.out.Write(record)
		if err == nil && out != len(record) {
			err = io.ErrShortWrite
		}
		if err != nil {
			return written, err
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

func (w *outputWriter) record(p []byte) []byte {
	if len(p) < minBlock && bytes.IndexByte(p, escape) < 0 {
		return p
	}
	if w.scratch == nil {
		w.scratch = make([]byte, headerSize+s2.MaxEncodedLen(outputBlock))
	}
	frame := w.scratch
	frame[0] = escape
	if len(p) >= minBlock {
		enc := s2.EncodeSnappy(frame[headerSize:], p)
		if headerSize+len(enc)+minSaving <= len(p) {
			frame[1] = 1
			binary.BigEndian.PutUint16(frame[2:], uint16(len(enc)))
			return frame[:headerSize+len(enc)]
		}
		if bytes.IndexByte(p, escape) < 0 {
			return p
		}
	}
	frame[1] = 0
	binary.BigEndian.PutUint16(frame[2:], uint16(len(p)))
	copy(frame[headerSize:], p)
	return frame[:headerSize+len(p)]
}

type outputReader struct {
	r       *bufio.Reader
	record  []byte
	decoded []byte
	pending []byte
}

func NewOutputReader(r io.Reader) io.Reader { return &outputReader{r: bufio.NewReader(r)} }

func (r *outputReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.pending) == 0 {
		first, err := r.r.Peek(1)
		if err != nil {
			return 0, err
		}
		if first[0] != escape {
			b, _ := r.r.Peek(r.r.Buffered())
			if i := bytes.IndexByte(b, escape); i >= 0 {
				b = b[:i]
			}
			n := copy(p, b)
			_, err := r.r.Discard(n)
			return n, err
		}
		if err := r.readRecord(); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func (r *outputReader) readRecord() error {
	var h [headerSize]byte
	if _, err := io.ReadFull(r.r, h[:]); err != nil {
		return err
	}
	n := int(binary.BigEndian.Uint16(h[2:]))
	if n == 0 || n > outputBlock || h[1] > 1 {
		return errors.New("invalid output record")
	}
	if r.record == nil {
		r.record = make([]byte, outputBlock)
	}
	b := r.record[:n]
	if _, err := io.ReadFull(r.r, b); err != nil {
		if err == io.EOF {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	if h[1] == 0 {
		r.pending = b
		return nil
	}
	size, err := snappy.DecodedLen(b)
	if err != nil || size <= 0 || size > outputBlock {
		return errors.New("invalid decoded output size")
	}
	if r.decoded == nil {
		r.decoded = make([]byte, outputBlock)
	}
	r.pending, err = snappy.Decode(r.decoded, b)
	return err
}
