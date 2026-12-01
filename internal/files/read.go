package files

import "io"

// ReadFile is an open local or SFTP file, including random access for archives.
type ReadFile interface {
	io.Reader
	io.ReaderAt
	io.Closer
}

type OpenReadFile func(path string) (ReadFile, int64, error)
