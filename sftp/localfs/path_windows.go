package localfs

import (
	"io/fs"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

const (
	windowsDriveList = `\\.\`
	sftpUNCPrefix    = "/unc/"
)

// DecodePath translates an SFTP or Windows path into a native filesystem path.
func DecodePath(name string) (string, error) { return decodePath(name, "") }

// LocalPath resolves a client path against WorkDir. An unqualified rooted path
// uses the volume of WorkDir, as in a Windows copy command.
func (h *ServerHandler) LocalPath(name string) (string, error) {
	native, err := decodePath(name, h.WorkDir)
	if err != nil || h.WorkDir == "" || filepath.IsAbs(native) {
		return native, err
	}
	return h.toLocalPath(native)
}

func decodePath(name, workDir string) (string, error) {
	if name == "/" && workDir == "" {
		return windowsDriveList, nil
	}
	name = filepath.ToSlash(name)
	if strings.ContainsRune(name, 0) {
		return "", fs.ErrInvalid
	}

	switch {
	case len(name) >= len("//?/UNC/") && strings.EqualFold(name[:len("//?/UNC/")], "//?/UNC/"):
		name = "//" + name[len("//?/UNC/"):]
	case strings.HasPrefix(name, "//?/"):
		name = name[len("//?/"):]
		if !isDrivePath(name) {
			return "", fs.ErrInvalid
		}
	case strings.HasPrefix(name, sftpUNCPrefix):
		name = "//" + name[len(sftpUNCPrefix):]
	case strings.HasPrefix(name, "/") && !strings.HasPrefix(name, "//"):
		name = name[1:]
		host, _, _ := strings.Cut(name, "/")
		if strings.EqualFold(host, "wsl$") || strings.EqualFold(host, "wsl.localhost") {
			name = "//" + name
		} else if !isDrivePath(name) {
			if workDir == "" {
				return "", fs.ErrInvalid
			}
			base, err := DecodePath(workDir)
			if err != nil {
				return "", err
			}
			volume := filepath.VolumeName(base)
			if volume == "" {
				return "", fs.ErrInvalid
			}
			name = filepath.ToSlash(volume) + "/" + name
		}
	}

	if strings.HasPrefix(name, "//") {
		host, tail, _ := strings.Cut(name[2:], "/")
		share, _, _ := strings.Cut(tail, "/")
		if !validUNCComponent(host) || !validUNCComponent(share) {
			return "", fs.ErrInvalid
		}
	}
	if isDrivePath(name) {
		if len(name) == 2 {
			name += "/"
		}
		if name[2] != '/' {
			return "", fs.ErrInvalid
		}
	}
	return filepath.Clean(filepath.FromSlash(name)), nil
}

func isDrivePath(name string) bool {
	return len(name) >= 2 && name[1] == ':' &&
		('A' <= name[0] && name[0] <= 'Z' || 'a' <= name[0] && name[0] <= 'z')
}

func validUNCComponent(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `?:*"<>|`)
}

// EncodePath translates an absolute native filesystem path for SFTP.
// UNC paths use /unc/server/share so path.Clean preserves their share name.
func EncodePath(name string) (string, error) {
	if name == windowsDriveList {
		return "/", nil
	}
	native, err := DecodePath(name)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(native) {
		return "", fs.ErrInvalid
	}
	name = strings.TrimSuffix(filepath.ToSlash(native), "/")
	if unc, ok := strings.CutPrefix(name, "//"); ok {
		return sftpUNCPrefix + unc, nil
	}
	return "/" + name, nil
}

func encodeLinkTarget(name string) (string, error) {
	if filepath.IsAbs(name) {
		return EncodePath(name)
	}
	if filepath.VolumeName(name) != "" || strings.HasPrefix(name, `\`) || strings.HasPrefix(name, "/") {
		return "", fs.ErrInvalid
	}
	return filepath.ToSlash(name), nil
}

func windowsExtendedPath(name string) (string, error) {
	if name == windowsDriveList {
		return "", fs.ErrInvalid
	}
	if !filepath.IsAbs(name) {
		var err error
		name, err = filepath.Abs(name)
		if err != nil {
			return "", err
		}
	}
	if unc, ok := strings.CutPrefix(name, `\\`); ok {
		return `\\?\UNC\` + unc, nil
	}
	return `\\?\` + name, nil
}

func windowsPathUTF16(name string) (*uint16, error) {
	native, err := windowsExtendedPath(name)
	if err != nil {
		return nil, err
	}
	return windows.UTF16PtrFromString(native)
}
