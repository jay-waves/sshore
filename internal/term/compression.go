package term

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
	minBlock     = 256
	outputBlock  = 8192 // the native terminal pump's read size
	outputEscape = 0xff
	headerSize   = 4
	minSaving    = 8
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
	if len(p) < minBlock && bytes.IndexByte(p, outputEscape) < 0 {
		return p
	}
	if w.scratch == nil {
		w.scratch = make([]byte, headerSize+s2.MaxEncodedLen(outputBlock))
	}
	frame := w.scratch
	frame[0] = outputEscape
	if len(p) >= minBlock {
		enc := s2.EncodeSnappy(frame[headerSize:], p)
		if headerSize+len(enc)+minSaving <= len(p) {
			frame[1] = 1
			binary.BigEndian.PutUint16(frame[2:], uint16(len(enc)))
			return frame[:headerSize+len(enc)]
		}
		if bytes.IndexByte(p, outputEscape) < 0 {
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
	record  *[outputBlock]byte
	decoded *[outputBlock]byte
	pending []byte
	header  [headerSize]byte
}

func NewOutputReader(r io.Reader) io.Reader { return &outputReader{r: bufio.NewReader(r)} }

func (r *outputReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.pending) > 0 {
		n := copy(p, r.pending)
		r.pending = r.pending[n:]
		return n, nil
	}
	first, err := r.r.Peek(1)
	if err != nil {
		return 0, err
	}
	if first[0] == outputEscape {
		return r.readRecord(p)
	}
	b, _ := r.r.Peek(min(len(p), r.r.Buffered()))
	if i := bytes.IndexByte(b, outputEscape); i >= 0 {
		b = b[:i]
	}
	return r.r.Read(p[:len(b)])
}

func (r *outputReader) readRecord(p []byte) (int, error) {
	if _, err := io.ReadFull(r.r, r.header[:]); err != nil {
		return 0, err
	}
	n := int(binary.BigEndian.Uint16(r.header[2:]))
	kind := r.header[1]
	if n == 0 || n > outputBlock || kind > 1 {
		return 0, errors.New("invalid output record")
	}
	// Snappy needs separate input and output. A short read also needs
	// storage owned by the reader for the bytes it will return next time.
	b := p
	if kind == 1 || n > len(p) {
		if r.record == nil {
			r.record = new([outputBlock]byte)
		}
		b = r.record[:]
	}
	b = b[:n]
	if _, err := io.ReadFull(r.r, b); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, err
	}
	if kind == 1 {
		size, err := snappy.DecodedLen(b)
		if err != nil || size <= 0 || size > outputBlock {
			return 0, errors.New("invalid decoded output size")
		}
		dst := p
		if size > len(p) {
			if r.decoded == nil {
				r.decoded = new([outputBlock]byte)
			}
			dst = r.decoded[:]
		}
		b, err = snappy.Decode(dst, b)
		if err != nil {
			return 0, err
		}
	}
	if len(b) > len(p) {
		r.pending = b[len(p):]
		return copy(p, b), nil
	}
	return len(b), nil
}
