package localfs

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

func renameNoReplace(oldpath, newpath string) error {
	return renameWindowsPath(oldpath, newpath, 0)
}

func posixRename(oldpath, newpath string) error {
	return renameWindowsPath(oldpath, newpath, windows.FILE_RENAME_REPLACE_IF_EXISTS|windows.FILE_RENAME_POSIX_SEMANTICS)
}

func renameWindowsPath(oldpath, newpath string, flags uint32) error {
	source, err := windowsPathUTF16(oldpath)
	if err != nil {
		return err
	}
	destination, err := windowsExtendedPath(newpath)
	if err != nil {
		return err
	}
	target, err := windows.UTF16FromString(destination)
	if err != nil {
		return err
	}
	// Rename the entry itself, including when it is a symlink or junction.
	handle, err := windows.CreateFile(source, windows.DELETE, mountFileShare,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)

	// FILE_RENAME_INFO carries the UTF-16 name in a variable-length tail.
	type fileRenameInfo struct {
		flags     uint32
		root      windows.Handle
		nameBytes uint32
		name      [1]uint16
	}
	var info fileRenameInfo
	size := int(unsafe.Offsetof(info.name)) + len(target)*2
	buffer := make([]byte, size)
	rename := (*fileRenameInfo)(unsafe.Pointer(&buffer[0]))
	rename.flags = flags
	rename.nameBytes = uint32((len(target) - 1) * 2)
	copy(unsafe.Slice(&rename.name[0], len(target)), target)
	return windows.SetFileInformationByHandle(handle, windows.FileRenameInfoEx, &buffer[0], uint32(size))
}
