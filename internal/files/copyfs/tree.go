package copyfs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jay-waves/sshore/internal/files"
)

// NewDirectoryServer exposes one opened directory through a read or write grant.
// The filesystem owns the root until Close removes any unfinished uploads.
func NewDirectoryServer(name string, write bool) (*Server, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("approved path must be a directory")
	}
	root, err := os.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		_ = root.Close()
		return nil, fmt.Errorf("approved directory changed; request again")
	}
	f := &Server{root: root, writeTree: write}
	if write {
		f.uploads = make(map[string]*copyUpload)
	}
	return f, nil
}

func treePath(name string) string {
	name = strings.TrimPrefix(name, "/")
	if name == "" || name == "." {
		return "."
	}
	for part := range strings.SplitSeq(name, "/") {
		if files.ValidateName(part) != nil {
			return ""
		}
	}
	return filepath.FromSlash(name)
}

func (f *Server) openTreeEntry(name string, directory bool) (*os.File, error) {
	info, err := f.root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !(directory && info.IsDir() || !directory && info.Mode().IsRegular()) {
		return nil, os.ErrPermission
	}
	return openRootEntry(f.root, name, info)
}

func openRootEntry(root *os.Root, name string, info os.FileInfo) (*os.File, error) {
	file, err := openRootCopySource(root, name)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		_ = file.Close()
		return nil, os.ErrPermission
	}
	return file, nil
}
