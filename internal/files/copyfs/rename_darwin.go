package copyfs

import "golang.org/x/sys/unix"

func RenameLocal(old, new string) error { return unix.RenamexNp(old, new, unix.RENAME_EXCL) }
