package archivefs

import "io"

// tarIndexSource batches adjacent TAR headers on one open file. After a long
// seek, two 512-byte blocks cover the last payload byte checked by archive/tar,
// any padding and the next header.
type tarIndexSource struct {
	source *io.SectionReader
	start  int64
	data   []byte
}

func (s *tarIndexSource) ReadAt(p []byte, off int64) (int, error) {
	i := off - s.start
	if i >= 0 && i <= int64(len(s.data)-len(p)) {
		return copy(p, s.data[i:]), nil
	}
	window := 2 * 512
	if len(s.data) > 0 && i >= 0 && i <= int64(len(s.data))+512 {
		window = 32 << 10
	}
	window = int(min(int64(window), s.source.Size()-off))
	if len(p) > window {
		return s.source.ReadAt(p, off)
	}
	if cap(s.data) < window {
		s.data = make([]byte, window)
	}
	n, err := s.source.ReadAt(s.data[:window], off)
	s.start, s.data = off, s.data[:n]
	if n = copy(p, s.data); n == len(p) {
		return n, nil
	}
	return n, err
}
