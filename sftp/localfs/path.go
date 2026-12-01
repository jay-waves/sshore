package localfs

import (
	"os"
	"path/filepath"
)

func (h *ServerHandler) toLocalPath(p string) (string, error) {
	name, err := DecodePath(p)
	if err != nil || h.WorkDir == "" || filepath.IsAbs(name) {
		return name, err
	}
	dir, err := DecodePath(h.WorkDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

func readLink(lpath string) (string, error) {
	target, err := os.Readlink(lpath)
	if err != nil {
		return "", err
	}
	return encodeLinkTarget(target)
}

func (h *ServerHandler) canonicalPath(name string) (string, error) {
	if name == "/" {
		return "/", nil
	}
	lpath, err := h.toLocalPath(name)
	if err != nil {
		return "", err
	}

	resolved, err := filepath.EvalSymlinks(lpath)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(resolved)
	if err != nil {
		return "", err
	}

	return EncodePath(abs)
}
