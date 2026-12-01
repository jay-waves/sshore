package localfs

import "golang.org/x/sys/windows"

func removeLocalPath(name string, directory bool) error {
	native, err := windowsPathUTF16(name)
	if err != nil {
		return err
	}
	if directory {
		return windows.RemoveDirectory(native)
	}
	return windows.DeleteFile(native)
}
