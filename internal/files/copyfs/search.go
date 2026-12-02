package copyfs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jay-waves/sshore/internal/files"
)

const (
	searchMaxDepth  = 64
	searchMaxPaths  = 25_000
	searchFileBytes = 8 << 20
	searchMaxBytes  = 128 << 20
	searchLineBytes = 64 << 10
	// Even after JSON escaping, the matches fit the managed control frame.
	searchReplyBytes = 8 << 10
)

var errSearchLimit = errors.New("search limit reached")

type contentScan struct {
	root       *os.Root
	query      []byte
	reader     *bufio.Reader
	result     files.ContentResults
	paths      int
	bytesRead  int64
	replyBytes int
}

func SearchContent(ctx context.Context, dir, query string) (files.ContentResults, error) {
	if err := files.ValidateContentQuery(query); err != nil {
		return files.ContentResults{}, err
	}
	if err := ctx.Err(); err != nil {
		return files.ContentResults{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return files.ContentResults{}, err
	}
	defer root.Close()
	directory, err := root.Open(".")
	if err != nil {
		return files.ContentResults{}, err
	}
	defer directory.Close()
	scan := contentScan{root: root, query: []byte(query), reader: bufio.NewReaderSize(nil, searchLineBytes)}
	err = scan.directory(ctx, directory, ".", 0)
	if errors.Is(err, errSearchLimit) || errors.Is(err, context.DeadlineExceeded) {
		scan.result.Limited = true
		return scan.result, nil
	}
	return scan.result, err
}

func (s *contentScan) directory(ctx context.Context, dir *os.File, relative string, depth int) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Read in batches so even a single enormous directory stays bounded.
		entries, err := dir.ReadDir(128)
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			s.paths++
			if s.paths > searchMaxPaths || s.bytesRead >= searchMaxBytes {
				return errSearchLimit
			}
			if !entry.IsDir() && !entry.Type().IsRegular() {
				continue
			}
			if err := s.entry(ctx, path.Join(relative, entry.Name()), depth); err != nil {
				return err
			}
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func (s *contentScan) entry(ctx context.Context, relative string, depth int) error {
	name := filepath.FromSlash(relative)
	info, err := s.root.Lstat(name)
	if err != nil {
		s.result.Unread = true
		return nil
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return nil
	}
	if info.IsDir() && depth >= searchMaxDepth || !info.IsDir() && info.Size() > searchFileBytes || !utf8.ValidString(relative) {
		s.result.Limited = true
		return nil
	}
	file, err := openRootEntry(s.root, name, info)
	if err != nil {
		s.result.Unread = true
		return nil
	}
	defer file.Close()
	if info.IsDir() {
		err = s.directory(ctx, file, relative, depth+1)
	} else {
		err = s.file(ctx, file, relative)
	}
	if err != nil && !errors.Is(err, errSearchLimit) && ctx.Err() == nil {
		s.result.Unread = true
		return nil
	}
	return err
}

func (s *contentScan) file(ctx context.Context, file *os.File, name string) error {
	limit := min(int64(searchFileBytes+1), searchMaxBytes-s.bytesRead)
	r := &io.LimitedReader{R: file, N: limit}
	defer func() { s.bytesRead += limit - r.N }()
	reader := s.reader
	reader.Reset(r)
	if prefix, _ := reader.Peek(4096); bytes.IndexByte(prefix, 0) >= 0 {
		return nil
	}
	long := false
	for line := 1; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := reader.ReadSlice('\n')
		if r.N == 0 && err == io.EOF {
			s.result.Limited = true
			return nil
		}
		if err == bufio.ErrBufferFull {
			long, s.result.Limited = true, true
			continue
		}
		data = bytes.TrimSuffix(bytes.TrimSuffix(data, []byte("\n")), []byte("\r"))
		if !long && utf8.Valid(data) && bytes.IndexByte(data, 0) < 0 {
			if at := bytes.Index(data, s.query); at >= 0 {
				excerpt := searchExcerpt(data, at)
				s.replyBytes += len(name) + len(excerpt)
				if len(s.result.Matches) >= files.MaxContentMatches || s.replyBytes > searchReplyBytes {
					return errSearchLimit
				}
				s.result.Matches = append(s.result.Matches, files.ContentMatch{Path: name, Line: line, Excerpt: excerpt})
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		long = false
		line++
	}
}

func searchExcerpt(line []byte, match int) string {
	start := max(0, match-24)
	for !utf8.RuneStart(line[start]) {
		start++
	}
	end := min(len(line), start+160)
	for end < len(line) && !utf8.RuneStart(line[end]) {
		end--
	}
	excerpt := strings.ReplaceAll(string(line[start:end]), "\t", " ")
	if start > 0 {
		excerpt = "…" + excerpt
	}
	if end < len(line) {
		excerpt += "…"
	}
	return excerpt
}
