// Package native loads the Windows runtime shipped alongside ssho.
package native

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// Load returns an owned reference. Restrict dependencies to the application
// directory and System32, even when the working directory is remote.
func Load() (*windows.DLL, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(filepath.Dir(exe), "ssho-native.dll")
	h, err := windows.LoadLibraryEx(path, 0, windows.LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR|windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", path, err)
	}
	return &windows.DLL{Name: path, Handle: h}, nil
}
