//go:build !windows

package localfs

// LocalPath resolves a client path against WorkDir.
func (h *ServerHandler) LocalPath(name string) (string, error) { return h.toLocalPath(name) }
